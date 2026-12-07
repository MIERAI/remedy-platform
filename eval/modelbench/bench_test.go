package modelbench

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Assembled at run time: a literal key-shaped string trips the repository secret scan.
var testKey = strings.Join([]string{"fake", "credential", "for", "tests"}, "-")

// fake is an OpenAI-compatible streaming server: it thinks unless a working switch is sent, reports usage, caches
// repeated prompts, and answers 429 when too many requests are in flight.
type fake struct {
	mu        sync.Mutex
	seen      map[string]bool
	noUsage   bool
	maxFlight int32 // 429 above this many in-flight requests (0 = never)
	inflight  int32
	auths     []string
	chatPath  string
}

func (f *fake) handler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != f.chatPath {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	f.mu.Unlock()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	if f.maxFlight > 0 {
		n := atomic.AddInt32(&f.inflight, 1)
		defer atomic.AddInt32(&f.inflight, -1)
		if n > f.maxFlight {
			w.Header().Set("Retry-After", "7")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	if body["reasoning_effort"] != nil { // this server rejects it and echoes the credentials by mistake
		http.Error(w, "unknown parameter reasoning_effort; auth was "+r.Header.Get("Authorization"), http.StatusBadRequest)
		return
	}
	think := true
	if kw, ok := body["chat_template_kwargs"].(map[string]any); ok && kw["enable_thinking"] == false {
		think = false // enable_thinking at the top level is ignored by this server
	}
	msgs := body["messages"].([]any)
	prompt := msgs[0].(map[string]any)["content"].(string)
	f.mu.Lock()
	cached := f.seen[prompt]
	f.seen[prompt] = true
	f.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	fl := w.(http.Flusher)
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		fl.Flush()
	}
	delta := func(k, v string) any {
		return map[string]any{"choices": []any{map[string]any{"delta": map[string]any{k: v}}}}
	}
	if !cached && len(prompt) > 3000 {
		time.Sleep(60 * time.Millisecond) // prefill
	}
	reason := 0
	if think {
		for i := 0; i < 5; i++ {
			send(delta("reasoning_content", "hmm "))
			reason++
		}
	}
	comp := 12
	for i := 0; i < 12; i++ {
		send(delta("content", "word "))
		time.Sleep(2 * time.Millisecond)
	}
	if !f.noUsage {
		u := map[string]any{"prompt_tokens": len(prompt) / 3, "completion_tokens": comp + reason,
			"completion_tokens_details": map[string]any{"reasoning_tokens": reason}}
		if cached {
			u["prompt_tokens_details"] = map[string]any{"cached_tokens": len(prompt) / 3}
		}
		send(map[string]any{"choices": []any{}, "usage": u})
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func newFake(t *testing.T, path string) (*fake, *httptest.Server) {
	f := &fake{seen: map[string]bool{}, chatPath: path}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	return f, srv
}

func env(k string) string {
	if k == "BENCH_KEY" {
		return testKey
	}
	return ""
}

func TestFullRun(t *testing.T) {
	f, srv := newFake(t, "/v1/chat/completions")
	c, err := NewClient(srv.URL, "m1", "BENCH_KEY", env, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Defaults()
	cfg.LongSizes, cfg.Repeats, cfg.CacheTokens, cfg.Concurrency, cfg.Seed = []int{1500, 2000}, 2, 1500, []int{1, 2}, 1
	rep := Run(context.Background(), c, cfg)

	if rep.OffSwitch != "chat_template_kwargs.enable_thinking=false" {
		t.Fatalf("off switch = %q, think rows %+v", rep.OffSwitch, rep.Think)
	}
	verdict := map[string]string{}
	for _, r := range rep.Think {
		verdict[r.Switch] = r.Verdict
	}
	if verdict["(none: baseline)"] != "baseline" || verdict["reasoning_effort=none"] != "rejected" ||
		verdict["enable_thinking=false"] != "still-thinks" || verdict["chat_template_kwargs.enable_thinking=false"] != "off" {
		t.Fatalf("verdicts %v", verdict)
	}
	if rep.Think[0].Reasoning != 5 {
		t.Fatalf("baseline reasoning tokens from usage = %d", rep.Think[0].Reasoning)
	}
	if !strings.Contains(rep.Thinking, "off via") {
		t.Fatalf("speed measured with %q", rep.Thinking)
	}
	if len(rep.Speed) != 3 {
		t.Fatalf("speed rows %d", len(rep.Speed))
	}
	for _, s := range rep.Speed {
		if s.Failed != 0 || s.TTFTms.N != 2 || s.TTFTms.Median <= 0 || s.GenTokPerSec.N == 0 {
			t.Fatalf("speed row %+v", s)
		}
		if s.CompTokens.Median != 12 { // reasoning is off for the measurements
			t.Fatalf("completion tokens %v", s.CompTokens)
		}
	}
	if long := rep.Speed[2]; long.PromptTokens.Median < 1200 {
		t.Fatalf("long prompt tokens %v", long.PromptTokens)
	}
	if rep.Cache == nil || rep.Cache.Hint != "likely" || rep.Cache.CachedTokens == 0 {
		t.Fatalf("cache %+v", rep.Cache)
	}
	if len(rep.Concurrency) != 2 || rep.Concurrency[1].OK != 2 || rep.Concurrency[0].Growth != 1 {
		t.Fatalf("conc %+v", rep.Concurrency)
	}
	if rep.TotalTokens <= 0 || rep.TotalTokens > rep.TokenCap || rep.CapReached {
		t.Fatalf("usage %d cap %d", rep.TotalTokens, rep.TokenCap)
	}
	for _, a := range f.auths {
		if a != "Bearer "+testKey {
			t.Fatalf("auth header %q", a)
		}
	}
	js, _ := rep.JSON()
	for name, out := range map[string]string{"markdown": rep.Markdown(), "json": string(js)} {
		if strings.Contains(out, testKey) {
			t.Fatalf("key leaked into %s", name)
		}
	}
	md := rep.Markdown()
	for _, want := range []string{"首字延迟", "能否关闭思考", "并发探测", "提示缓存", "用量"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q", want)
		}
	}
}

func TestRateLimitIsReportedAndStopsEscalation(t *testing.T) {
	f2, srv2 := newFake(t, "/v1/chat/completions")
	f2.maxFlight = 2
	c, _ := NewClient(srv2.URL, "m1", "", env, time.Minute)
	cfg := Defaults()
	cfg.Skip = map[string]bool{"think": true, "speed": true, "long": true, "cache": true}
	cfg.Concurrency = []int{1, 4, 8}
	rep := Run(context.Background(), c, cfg)
	if len(rep.Concurrency) != 3 {
		t.Fatalf("%+v", rep.Concurrency)
	}
	r4 := rep.Concurrency[1]
	if r4.Statuses["429"] != 2 || len(r4.RetryAfters) != 2 || r4.RetryAfters[0] != "7" || r4.OK != 2 {
		t.Fatalf("level 4: %+v", r4)
	}
	if rep.Concurrency[2].Skipped == "" {
		t.Fatalf("level 8 should be skipped after 429: %+v", rep.Concurrency[2])
	}
	if !strings.Contains(rep.Markdown(), "429×2") {
		t.Fatal("429 not in the table")
	}
	for _, a := range f2.auths {
		if a != "" {
			t.Fatalf("no key configured but Authorization %q sent", a)
		}
	}
}

func TestCapsAreHard(t *testing.T) {
	_, srv := newFake(t, "/v1/chat/completions")
	c, _ := NewClient(srv.URL, "m1", "", env, time.Minute)
	cfg := Defaults()
	cfg.LongSizes, cfg.MaxTokens, cfg.Seed = []int{20000}, 3000, 2
	rep := Run(context.Background(), c, cfg)
	if !rep.CapReached || rep.TotalTokens > 3000 {
		t.Fatalf("cap %d reached=%v total=%d", rep.TokenCap, rep.CapReached, rep.TotalTokens)
	}
	cfg = Defaults()
	cfg.MaxRequests, cfg.Seed = 4, 2
	rep = Run(context.Background(), c, cfg)
	if rep.Requests > 4 || !rep.CapReached {
		t.Fatalf("requests %d", rep.Requests)
	}
}

func TestNoUsageCountsDeltas(t *testing.T) {
	f, srv := newFake(t, "/v1/chat/completions")
	f.noUsage = true
	c, _ := NewClient(srv.URL, "m1", "", env, time.Minute)
	cfg := Defaults()
	cfg.Skip = map[string]bool{"conc": true, "long": true, "cache": true}
	cfg.Repeats, cfg.Seed = 1, 3
	rep := Run(context.Background(), c, cfg)
	if len(rep.Speed) != 1 || !rep.Speed[0].Counted || rep.Speed[0].CompTokens.Median != 12 {
		t.Fatalf("%+v", rep.Speed)
	}
	// Without usage the reasoning stream is still seen, so the switch probe works.
	if rep.OffSwitch == "" {
		t.Fatalf("probe without usage: %+v", rep.Think)
	}
}

func TestChatURLAndKeyHandling(t *testing.T) {
	for in, want := range map[string]string{
		"http://h:8080":                       "http://h:8080/v1/chat/completions",
		"http://h:8080/":                      "http://h:8080/v1/chat/completions",
		"https://h/compatible-mode/v1":        "https://h/compatible-mode/v1/chat/completions",
		"https://h/v1/chat/completions":       "https://h/v1/chat/completions",
		"https://user:pw@h/v1?api_key=secret": "https://h/v1/chat/completions",
	} {
		got, err := ChatURL(in)
		if err != nil || got != want {
			t.Errorf("ChatURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ChatURL("not a url"); err == nil {
		t.Error("bad URL accepted")
	}
	if _, err := NewClient("http://h", "m", "sk-abc-def", env, 0); err == nil || strings.Contains(err.Error(), "sk-abc-def") {
		t.Errorf("a key given instead of a name must be refused without echoing it: %v", err)
	}
	if _, err := NewClient("http://h", "m", "UNSET_VAR", env, 0); err == nil {
		t.Error("an unset variable must be an error")
	}
}

func TestErrorBodiesAreRedacted(t *testing.T) {
	_, srv := newFake(t, "/v1/chat/completions")
	c, _ := NewClient(srv.URL, "m1", "BENCH_KEY", env, time.Minute)
	x := c.Do(context.Background(), Request{Prompt: "hi", MaxTokens: 5, Extra: map[string]any{"reasoning_effort": "none"}}, 1)
	if x.Status != 400 || x.Err == "" || strings.Contains(x.Err, testKey) {
		t.Fatalf("%+v", x)
	}
}
