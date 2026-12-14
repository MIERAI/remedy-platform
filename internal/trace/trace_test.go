package trace

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

type textSource struct{ text string }

func (s textSource) Name() string { return "prometheus" }
func (s textSource) Query(context.Context, port.Query) (port.Result, error) {
	return port.Result{Text: s.text}, nil
}

type helpSource struct{ textSource }

func (helpSource) QueryLanguage() string { return "PromQL" }

type replyModel struct{ reply string }

func (m replyModel) ID() string                                       { return "m" }
func (m replyModel) Complete(context.Context, string) (string, error) { return m.reply, nil }

type enrich func(*contract.Symptom)

func (f enrich) Enrich(_ context.Context, s *contract.Symptom) error { f(s); return nil }

// Secret values never reach the trace file: query results, model replies, documents a provider added and labels are
// redacted (and the events say so); prompts are only hashed.
func TestTraceRedactsSecrets(t *testing.T) {
	const (
		pw    = "hunter2-very-secret"
		tok   = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
		inURL = "postgres://app:s3cr3t-pass@db:5432/x"
	)
	dir := t.TempDir()
	tr := &Tracer{Dir: dir}
	ctx, rec := tr.Begin(context.Background(), port.Incident{ID: "inc-1", Symptom: contract.Symptom{ID: "s1",
		Annotations: map[string]string{"note": "DB_PASSWORD=" + pw}}}, time.Now(), false)
	s := contract.Symptom{ID: "s1"}
	p := tr.Contexts([]port.ContextProvider{enrich(func(s *contract.Symptom) {
		s.Annotations = map[string]string{"workload_spec": "env:\n  - name: DB_PASSWORD\n    value: " + pw + "\n", "dsn": inURL}
		s.Target.Labels = map[string]string{"token": tok}
	})})[0]
	if err := p.Enrich(ctx, &s); err != nil {
		t.Fatal(err)
	}
	if s.Annotations["dsn"] != inURL {
		t.Fatal("the live symptom was changed by the trace")
	}
	src := tr.Source(textSource{"password: " + pw})
	jsrc := tr.Source(textSource{`{"env":[{"name":"DB_PASSWORD","value":"` + pw + `"}],"apiToken":"` + pw + `"}`})
	if _, err := jsrc.Query(ctx, port.Query{Source: "prometheus", Expr: "k8s:env"}); err != nil {
		t.Fatal(err)
	}
	if res, _ := src.Query(ctx, port.Query{Source: "prometheus", Expr: "up"}); !strings.Contains(res.Text, pw) {
		t.Fatal("the live result was changed by the trace")
	}
	m := tr.Model(replyModel{`{"action":"give_up","reason":"token ` + tok + `"}`})
	if _, err := m.Complete(ctx, "the prompt mentions "+pw); err != nil {
		t.Fatal(err)
	}
	if err := rec.End(Decision{State: "report-only"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(tr.Path("inc-1"))
	if err != nil {
		t.Fatal(err)
	}
	out := string(b)
	for _, secret := range []string{pw, tok, "s3cr3t-pass", "the prompt mentions"} {
		if strings.Contains(out, secret) {
			t.Errorf("trace holds %q", secret)
		}
	}
	if !strings.Contains(out, "REDACTED") || !strings.Contains(out, `"redacted":true`) {
		t.Errorf("no redaction mark:\n%s", out)
	}
	evs, err := ReadFile(tr.Path("inc-1"))
	if err != nil || len(evs) != 6 {
		t.Fatalf("%d events, %v", len(evs), err)
	}
}

// Off: a nil tracer wraps nothing and records nothing.
func TestNilTracerWrapsNothing(t *testing.T) {
	var tr *Tracer
	src := textSource{"x"}
	if tr.Source(src) != port.Source(src) || tr.Model(replyModel{}) != port.Model(replyModel{}) {
		t.Fatal("nil tracer wrapped")
	}
	ps := []port.ContextProvider{enrich(func(*contract.Symptom) {})}
	if got := tr.Contexts(ps); &got[0] != &ps[0] {
		t.Fatal("nil tracer wrapped providers")
	}
	ctx, rec := tr.Begin(context.Background(), port.Incident{ID: "x"}, time.Now(), false)
	if rec != nil || FromContext(ctx) != nil || rec.End(Decision{}) != nil {
		t.Fatal("nil tracer recorded")
	}
}

// The wrappers keep the optional interfaces the AI prompt reads (query help), and add none.
func TestSourceWrapperKeepsHelp(t *testing.T) {
	tr := &Tracer{Sink: func(Event) {}}
	if _, ok := tr.Source(helpSource{}).(queryHelp); !ok {
		t.Error("help lost")
	}
	if _, ok := tr.Source(textSource{}).(queryHelp); ok {
		t.Error("help added")
	}
	p := NewPlayer(Attempt{})
	if _, ok := p.Source("x", helpSource{}).(queryHelp); !ok {
		t.Error("replay source lost help")
	}
}

// The prompt hash ignores the per-run nonce only.
func TestPromptHash(t *testing.T) {
	a := PromptHash("sys", "<<<DATA 0123456789abcdef symptom>>>\nx\n<<<END DATA 0123456789abcdef symptom>>>")
	b := PromptHash("sys", "<<<DATA fedcba9876543210 symptom>>>\nx\n<<<END DATA fedcba9876543210 symptom>>>")
	c := PromptHash("sys", "<<<DATA fedcba9876543210 symptom>>>\ny\n<<<END DATA fedcba9876543210 symptom>>>")
	if a != b || a == c {
		t.Fatalf("%s %s %s", a, b, c)
	}
}
