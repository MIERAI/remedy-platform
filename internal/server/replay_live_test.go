package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/trace"
)

// fakeOpenAI: an OpenAI-compatible /v1/chat/completions server answering replies in order (the last again when used
// up); status != 0 answers that HTTP status instead.
type fakeOpenAI struct {
	mu      sync.Mutex
	replies []string
	status  int
	prompts []string // the user messages received
}

func (f *fakeOpenAI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/chat/completions" {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Messages []struct{ Role, Content string } `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range body.Messages {
		if m.Role == "user" {
			f.prompts = append(f.prompts, m.Content)
		}
	}
	if f.status != 0 {
		http.Error(w, "down", f.status)
		return
	}
	reply := f.replies[min(len(f.prompts)-1, len(f.replies)-1)]
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"content": reply}, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 7},
	})
}

// liveSetup records one AI incident (the scripted model concludes, as in the replay corpus) and returns its attempts
// and the configuration with the model command pointed at eval/openai-model.py and a fake OpenAI server.
func liveSetup(t *testing.T, f *fakeOpenAI, extraYAML string) (*Config, []trace.Attempt) {
	t.Helper()
	return liveSetupProm(t, f, extraYAML, "http://127.0.0.1:1")
}

// liveSetupProm: liveSetup with the replayed configuration's Prometheus at promURL (the recording was made against
// a dead address: only the replay's configuration points there).
func liveSetupProm(t *testing.T, f *fakeOpenAI, extraYAML, promURL string) (*Config, []trace.Attempt) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	dir := t.TempDir()
	corpusAI(t, dir, []string{concludeJobError})
	attempts, err := trace.Load(filepath.Join(dir, "state", "traces"))
	if err != nil || len(attempts) != 1 {
		t.Fatalf("attempts: %v %d", err, len(attempts))
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv("OPENAI_URL", srv.URL)
	t.Setenv("OPENAI_API_KEY", "") // never a real key
	t.Setenv("OPENAI_RETRIES", "0")
	script, err := filepath.Abs("../../eval/openai-model.py")
	if err != nil {
		t.Fatal(err)
	}
	mcfg := filepath.Join(t.TempDir(), "model.yaml")
	if err := os.WriteFile(mcfg, []byte("ai:\n  model: primary-model\n  command: [python3, "+script+"]\n  timeout: 1m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mo, err := LoadModelOverride(mcfg)
	if err != nil {
		t.Fatal(err)
	}
	c, err := loadCfg(t, dir, strings.Replace(escalateBase, "%URL%", promURL, 1)+"trace: {enabled: true}\n"+extraYAML)
	if err != nil {
		t.Fatal(err)
	}
	mo.Apply(c)
	if c.AI.Model != "primary-model" || c.AI.Command[0] != "python3" {
		t.Fatalf("override not applied: %+v", c.AI)
	}
	return c, attempts
}

func TestReplayLiveSameAnswer(t *testing.T) {
	f := &fakeOpenAI{replies: []string{concludeJobError}}
	c, attempts := liveSetup(t, f, "")
	r := ReplayLive(context.Background(), c, attempts[0], LiveOptions{Timeout: time.Minute})
	if r.Error != "" {
		t.Fatalf("error: %s", r.Error)
	}
	if r.Changed || r.New == nil || r.New.Category != "crash_loop_bad_config" || r.Recorded.Category != "crash_loop_bad_config" {
		t.Errorf("recorded %+v new %+v changed %v", r.Recorded, r.New, r.Changed)
	}
	if r.ModelCalls != 1 || r.RecordedModelCalls != 1 || r.TokensIn != 100 || r.TokensOut != 7 {
		t.Errorf("calls %d/%d tokens %d/%d", r.ModelCalls, r.RecordedModelCalls, r.TokensIn, r.TokensOut)
	}
	// the prompt is rebuilt from the recorded evidence: unchanged code and configuration give the recorded prompt
	if r.FirstPromptSame == nil || !*r.FirstPromptSame {
		t.Errorf("first prompt same = %v, want true", r.FirstPromptSame)
	}
	if len(f.prompts) != 1 || !strings.Contains(f.prompts[0], "backup") {
		t.Errorf("the live model got %d prompts", len(f.prompts))
	}
	if r.UnrecordedQueries != 0 || r.GateMisses != 0 {
		t.Errorf("misses: %d queries %d gate", r.UnrecordedQueries, r.GateMisses)
	}
}

func TestReplayLiveChangedAnswer(t *testing.T) {
	f := &fakeOpenAI{replies: []string{`{"action":"give_up","reason":"no category fits the evidence"}`}}
	c, attempts := liveSetup(t, f, "")
	r := ReplayLive(context.Background(), c, attempts[0], LiveOptions{Timeout: time.Minute})
	if r.Error != "" {
		t.Fatalf("error: %s", r.Error)
	}
	if !r.Changed || r.New == nil || r.New.Category == r.Recorded.Category {
		t.Errorf("recorded %+v new %+v changed %v", r.Recorded, r.New, r.Changed)
	}
}

// A query the recorded run did not ask has no answer: the model gets an error, the line counts it, the run goes on.
func TestReplayLiveUnrecordedQuery(t *testing.T) {
	f := &fakeOpenAI{replies: []string{
		`{"action":"query","queries":[{"source":"prometheus","expr":"up{job=\"never-asked\"}"}]}`,
		concludeJobError,
	}}
	c, attempts := liveSetup(t, f, "")
	r := ReplayLive(context.Background(), c, attempts[0], LiveOptions{Timeout: time.Minute})
	if r.Error != "" {
		t.Fatalf("error: %s", r.Error)
	}
	if r.UnrecordedQueries != 1 || r.ModelCalls != 2 || r.TokensIn != 200 {
		t.Errorf("unrecorded %d calls %d tokens %d", r.UnrecordedQueries, r.ModelCalls, r.TokensIn)
	}
	if len(f.prompts) != 2 || !strings.Contains(f.prompts[1], "not recorded") {
		t.Errorf("the second prompt should say the query has no recorded answer")
	}
	if r.Changed {
		t.Errorf("same conclusion, changed = true: %+v", r.New)
	}
	if r.UnrecordedBySource["prometheus"] != 1 || len(r.AnsweredBySource) != 0 {
		t.Errorf("by source: unrecorded %v answered %v", r.UnrecordedBySource, r.AnsweredBySource)
	}
}

// fakeProm: a Prometheus answering every instant query with one sample of value; the requests are kept.
type fakeProm struct {
	mu    sync.Mutex
	value string
	got   []url.Values
}

func (p *fakeProm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	p.mu.Lock()
	p.got = append(p.got, r.Form)
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"job":"never-asked"},"value":[1,"`+p.value+`"]}]}}`)
}

// With the source answered (--answer-unrecorded prometheus), the query the recording lacks goes to the configured
// Prometheus (in practice one on the run's TSDB copy), the model sees its answer, and the line counts it as answered,
// not unrecorded. The recorded queries are still answered from the trace (the fake gets only the new one).
func TestReplayLiveAnswersUnrecordedQuery(t *testing.T) {
	f := &fakeOpenAI{replies: []string{
		`{"action":"query","queries":[{"source":"prometheus","expr":"up{job=\"never-asked\"}"}]}`,
		concludeJobError,
	}}
	prom := &fakeProm{value: "4242"}
	ps := httptest.NewServer(prom)
	defer ps.Close()
	c, attempts := liveSetupProm(t, f, "", ps.URL)
	r := ReplayLive(context.Background(), c, attempts[0], LiveOptions{Timeout: time.Minute, Answer: []string{"prometheus"}})
	if r.Error != "" {
		t.Fatalf("error: %s", r.Error)
	}
	if r.UnrecordedQueries != 0 || r.UnrecordedBySource["prometheus"] != 1 || r.AnsweredBySource["prometheus"] != 1 {
		t.Errorf("unrecorded %d by source %v answered %v", r.UnrecordedQueries, r.UnrecordedBySource, r.AnsweredBySource)
	}
	if len(f.prompts) != 2 || !strings.Contains(f.prompts[1], "4242") || strings.Contains(f.prompts[1], "not recorded") {
		t.Errorf("the second prompt should carry the configured source's answer")
	}
	prom.mu.Lock()
	defer prom.mu.Unlock()
	if len(prom.got) != 1 || prom.got[0].Get("query") != `up{job="never-asked"}` {
		t.Fatalf("prometheus got %v, want only the unrecorded query", prom.got)
	}
	// asked at a fixed time (the query's own, else the recorded diagnosis time), never the copy's "now"
	if prom.got[0].Get("time") == "" {
		t.Errorf("the unrecorded query was asked without a time: %v", prom.got[0])
	}
}

// Today's vocabulary shapes the rebuilt prompt: a configuration the recording was not made under gives another prompt.
func TestReplayLiveVocabChangesPrompt(t *testing.T) {
	f := &fakeOpenAI{replies: []string{concludeJobError}}
	c, attempts := liveSetup(t, f, "")
	c.Vocab = "v0.3"
	r := ReplayLive(context.Background(), c, attempts[0], LiveOptions{Timeout: time.Minute})
	if r.Error != "" {
		t.Fatalf("error: %s", r.Error)
	}
	if r.FirstPromptSame == nil || *r.FirstPromptSame {
		t.Errorf("first prompt same = %v, want false under another vocabulary", r.FirstPromptSame)
	}
}

func TestReplayLiveModelDown(t *testing.T) {
	f := &fakeOpenAI{status: http.StatusInternalServerError}
	c, attempts := liveSetup(t, f, "")
	r := ReplayLive(context.Background(), c, attempts[0], LiveOptions{Timeout: time.Minute})
	if r.Error == "" {
		t.Errorf("a failing model must give an error, got %+v", r.New)
	}
}

// Without --live-model nothing changes: the same trace replays from the recording without a difference.
func TestReplayLiveOffUnchanged(t *testing.T) {
	f := &fakeOpenAI{replies: []string{"unused"}}
	c, attempts := liveSetup(t, f, "")
	rs, err := Replay(context.Background(), c, attempts)
	if err != nil {
		t.Fatal(err)
	}
	if !ReplayClean(rs) || len(f.prompts) != 0 {
		t.Errorf("replay: %+v, live calls %d", rs, len(f.prompts))
	}
}
