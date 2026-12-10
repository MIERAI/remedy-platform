package eval

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// runOpenAIModel runs eval/openai-model.py against a fake /v1/chat/completions server and returns what the script
// sent, plus its stdout / stderr.
func runOpenAIModel(t *testing.T, finish string, env ...string) (sent map[string]any, auth, stdout, stderr string) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&sent)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"content": "the answer", "reasoning_content": "hidden thoughts"},
				"finish_reason": finish,
			}},
			"usage": map[string]any{"prompt_tokens": 12, "completion_tokens": 3},
		})
	}))
	defer srv.Close()
	cmd := exec.Command("python3", "openai-model.py", "--model", "m1", "--system", "be brief")
	cmd.Env = append(os.Environ(), append([]string{"OPENAI_URL=" + srv.URL + "/"}, env...)...)
	cmd.Stdin = strings.NewReader("what broke?")
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	if err := cmd.Run(); err != nil {
		t.Fatalf("openai-model.py: %v\n%s", err, se.String())
	}
	return sent, auth, so.String(), se.String()
}

func TestOpenAIModelDefaults(t *testing.T) {
	sent, auth, out, errOut := runOpenAIModel(t, "stop")
	if out != "the answer" {
		t.Errorf("stdout = %q, want the content only (reasoning_content is ignored)", out)
	}
	if !strings.HasPrefix(errOut, "tokens prompt=12 out=3 secs=") || strings.Contains(errOut, "truncated") {
		t.Errorf("stderr = %q", errOut)
	}
	if auth != "" {
		t.Errorf("Authorization = %q without OPENAI_API_KEY", auth)
	}
	if sent["model"] != "m1" || sent["temperature"] != 0.2 || sent["max_tokens"] != 2048.0 || sent["stream"] != false {
		t.Errorf("request = %v", sent)
	}
	if kw, _ := sent["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != false {
		t.Errorf("thinking must be off by default: %v", sent["chat_template_kwargs"])
	}
	msgs, _ := sent["messages"].([]any)
	if len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" || msgs[1].(map[string]any)["content"] != "what broke?" {
		t.Errorf("messages = %v", msgs)
	}
}

func TestOpenAIModelEnv(t *testing.T) {
	sent, auth, _, errOut := runOpenAIModel(t, "length", "OPENAI_API_KEY=k1", "OPENAI_THINK=1", "OPENAI_MAX_TOKENS=0", "OPENAI_TEMPERATURE=0.7")
	if auth != "Bearer k1" {
		t.Errorf("Authorization = %q", auth)
	}
	if _, has := sent["max_tokens"]; has {
		t.Errorf("max_tokens must be absent when OPENAI_MAX_TOKENS=0: %v", sent)
	}
	if sent["temperature"] != 0.7 {
		t.Errorf("temperature = %v", sent["temperature"])
	}
	if kw, _ := sent["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != true {
		t.Errorf("OPENAI_THINK=1 must enable thinking: %v", sent["chat_template_kwargs"])
	}
	if !strings.HasSuffix(strings.TrimSpace(errOut), "truncated") {
		t.Errorf("finish_reason=length must log truncated: %q", errOut)
	}
}

// A hosted API: reasoning_effort is sent when asked for, and a 429 / 5xx is retried (Retry-After honoured), a 4xx is not.
func TestOpenAIModelReasoningEffortAndRetry(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	// The handler runs on the server's goroutines: the counter is atomic and sent is guarded (go test -race).
	var mu sync.Mutex
	var sent map[string]any
	var calls atomic.Int32
	status := []int{429, 503, 200}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1)) - 1
		code := 500
		if n < len(status) {
			code = status[n]
		}
		if code != 200 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(code)
			return
		}
		var got map[string]any
		_ = json.NewDecoder(r.Body).Decode(&got)
		mu.Lock()
		sent = got
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": "ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 1},
		})
	}))
	defer srv.Close()
	cmd := exec.Command("python3", "openai-model.py", "--model", "m1")
	cmd.Env = append(os.Environ(), "OPENAI_URL="+srv.URL, "OPENAI_REASONING_EFFORT=none")
	cmd.Stdin = strings.NewReader("x")
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	if err := cmd.Run(); err != nil {
		t.Fatalf("openai-model.py: %v\n%s", err, se.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if so.String() != "ok" || calls.Load() != 3 || sent["reasoning_effort"] != "none" {
		t.Errorf("stdout=%q calls=%d sent=%v", so.String(), calls.Load(), sent)
	}
	if !strings.Contains(se.String(), "tokens prompt=5 out=1 secs=") || !strings.Contains(se.String(), "retries=2") {
		t.Errorf("stderr = %q", se.String())
	}
}

func TestOpenAIModelNoRetryOn4xx(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(400) }))
	defer srv.Close()
	cmd := exec.Command("python3", "openai-model.py", "--model", "m1")
	cmd.Env = append(os.Environ(), "OPENAI_URL="+srv.URL)
	cmd.Stdin = strings.NewReader("x")
	if err := cmd.Run(); err == nil || calls.Load() != 1 {
		t.Errorf("err=%v calls=%d, want a failure after one call", err, calls.Load())
	}
}
