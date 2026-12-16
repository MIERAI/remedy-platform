package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	c, err := loadCfg(t, dir, strings.Replace(escalateBase, "%URL%", "http://127.0.0.1:1", 1)+"trace: {enabled: true}\n"+extraYAML)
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
	r := ReplayLive(context.Background(), c, attempts[0], time.Minute)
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
	r := ReplayLive(context.Background(), c, attempts[0], time.Minute)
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
	r := ReplayLive(context.Background(), c, attempts[0], time.Minute)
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
}

// Today's vocabulary shapes the rebuilt prompt: a configuration the recording was not made under gives another prompt.
func TestReplayLiveVocabChangesPrompt(t *testing.T) {
	f := &fakeOpenAI{replies: []string{concludeJobError}}
	c, attempts := liveSetup(t, f, "")
	c.Vocab = "v0.3"
	r := ReplayLive(context.Background(), c, attempts[0], time.Minute)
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
	r := ReplayLive(context.Background(), c, attempts[0], time.Minute)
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
