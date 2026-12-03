package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Report-only mode with the real rule engine: hotspot-row-lock matches and has a fix, but the loop
// never reaches the proposer or the forge; it writes the report, records report-only, and closes the
// incident (without a second outcome) when the alert is gone.
func TestReportOnlyNeverProposes(t *testing.T) {
	h := newHarness(t, Options{ReportOnly: true})
	if h.s.d.Proposer != nil || h.s.d.Forge != nil || h.s.d.Verifier != nil {
		t.Fatal("report-only server kept a proposer / forge / verifier")
	}
	h.fire("FactoryHotKeySkew")
	r := h.once(t)
	inc := h.only(t)
	if inc.State != StateReportOnly || len(h.prop.calls) != 0 || len(r.PRs) != 0 {
		t.Fatalf("state %s, proposer calls %d, PRs %v", inc.State, len(h.prop.calls), r.PRs)
	}
	if inc.Diagnosis == nil || inc.Diagnosis.Rule != "hotspot-row-lock" || inc.Diagnosis.Fix == nil {
		t.Fatalf("diagnosis %+v", inc.Diagnosis)
	}
	if len(h.ledger.got) != 1 || h.ledger.got[0].State != contract.OutcomeReportOnly || h.ledger.got[0].By != "rule" {
		t.Fatalf("ledger %+v", h.ledger.got)
	}
	if len(r.Reports) != 1 {
		t.Fatalf("reports %v", r.Reports)
	}
	md := read(t, r.Reports[0])
	for _, want := range []string{"只出报告", "规则 `hotspot-row-lock`", "同时抢", "`mode: report-only`", "| ✓ |", "排除的修法"} {
		if !strings.Contains(md, want) {
			t.Errorf("report lacks %q:\n%s", want, md)
		}
	}
	// the alert stops: closed, no second outcome, report notes it
	h.fire()
	h.clock.add(time.Minute)
	h.once(t)
	if inc := h.only(t); inc.State != StateResolved || len(h.ledger.got) != 1 {
		t.Fatalf("state %s, outcomes %d", inc.State, len(h.ledger.got))
	}
	if md := read(t, r.Reports[0]); !strings.Contains(md, "## 后续") {
		t.Fatal("closing note missing")
	}
	if _, err := New(Deps{Store: h.store, Diagnoser: h.s.d.Diagnoser}, Options{ReportOnly: true}); err == nil || !strings.Contains(err.Error(), "reporter") {
		t.Fatalf("report-only without a reporter: %v", err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fakePromHTTP: a Prometheus HTTP API that only answers GET /api/v1/query and GET /api/v1/rules (the
// alert-rule context); anything else fails the test.
type fakePromHTTP struct {
	t     *testing.T
	start time.Time
	mu    sync.Mutex
	asked []string
	times []string
	rules int
}

func (f *fakePromHTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/rules" {
		f.mu.Lock()
		f.rules++
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"status":"success","data":{"groups":[{"name":"kube-apps","rules":[{"type":"alerting","name":"KubeJobFailed","query":"kube_job_failed{job=\"kube-state-metrics\"} > 0","duration":900,"labels":{"severity":"warning"}}]}]}}`))
		return
	}
	if r.Method != http.MethodGet || r.URL.Path != "/api/v1/query" {
		f.t.Errorf("write or non-query request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "no", http.StatusForbidden)
		return
	}
	q := r.URL.Query().Get("query")
	f.mu.Lock()
	f.asked = append(f.asked, q)
	f.times = append(f.times, r.URL.Query().Get("time"))
	f.mu.Unlock()
	vec := func(series ...string) {
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[%s]}}`, strings.Join(series, ","))
	}
	job := `"alertname":"KubeJobFailed","namespace":"backup","job_name":"offsite-backup-29930117","severity":"warning","job":"kube-state-metrics"`
	switch {
	case strings.HasPrefix(q, "ALERTS_FOR_STATE"):
		vec(fmt.Sprintf(`{"metric":{%s},"value":[1,"%d"]}`, job, f.start.Unix()))
	case strings.HasPrefix(q, "ALERTS{"):
		vec(fmt.Sprintf(`{"metric":{"__name__":"ALERTS","alertstate":"firing",%s},"value":[1,"1"]}`, job),
			`{"metric":{"__name__":"ALERTS","alertstate":"firing","alertname":"Watchdog","severity":"none"},"value":[1,"1"]}`)
	case strings.Contains(q, "kube_job_failed"):
		vec(`{"metric":{"job_name":"offsite-backup-29930117","namespace":"backup"},"value":[1,"1"]}`)
	case strings.Contains(q, "last_terminated_reason"):
		vec(`{"metric":{"namespace":"backup","pod":"offsite-backup-29930117-abcde","reason":"Error"},"value":[1,"1"]}`)
	default:
		vec()
	}
}

// scriptedModel: replies in order and keeps the system prompt it was given.
type scriptedModel struct {
	replies []string
	system  string
	first   string // the first user message (incident + docs)
	n       int
	id      string // "" = fake-model
}

func (m *scriptedModel) ID() string {
	if m.id != "" {
		return m.id
	}
	return "fake-model"
}
func (m *scriptedModel) Complete(ctx context.Context, p string) (string, error) {
	return m.CompleteSystem(ctx, "", p)
}
func (m *scriptedModel) CompleteSystem(_ context.Context, system, p string) (string, error) {
	m.system = system
	if m.first == "" {
		m.first = p
	}
	if m.n >= len(m.replies) {
		return `{"action":"give_up","reason":"script ended"}`, nil
	}
	m.n++
	return m.replies[m.n-1], nil
}

// The serve wiring in report-only mode with the AI against a (fake) Prometheus over HTTP: no store,
// forge or proposer beyond the store is needed; the AI learns PromQL, every request is a GET query at
// the incident time, claims are re-checked, the gate (from the ledger) keeps it report-only anyway.
func TestBuildReportOnlyWithAI(t *testing.T) {
	start := time.Date(2026, 11, 27, 19, 31, 27, 0, time.UTC)
	fake := &fakePromHTTP{t: t, start: start}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	dir := t.TempDir()
	cfg := `
mode: report-only
reports: reports
state: state
sources:
  prometheus: {type: prometheus, url: "` + srv.URL + `"}
intake:
  alerts:
    source: prometheus
    presets: [ignore-meta, kube-prometheus]
ai:
  model: fake-model
  command: [/bin/false]
  timeout: 1m
  max_turns: 4
  max_queries: 6
  sources: [prometheus]
`
	p := filepath.Join(dir, "remedy.yaml")
	if err := os.WriteFile(p, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	store, ledger := newStore(), &fakeLedger{}
	b, err := Build(c, Wiring{
		Store:  func(*Config) (port.Store, error) { return store, nil },
		Ledger: func(*Config) (port.Ledger, error) { return ledger, nil },
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	eng := b.Server.d.Diagnoser.(*diagnose.Engine)
	if eng.Gate == nil {
		t.Fatal("no accuracy gate although a ledger is configured")
	}
	fb := eng.Fallback.(*AIFallback)
	model := &scriptedModel{replies: []string{
		`{"action":"query","queries":[{"source":"prometheus","expr":"kube_job_failed{namespace=\"backup\"} > 0"},{"source":"prometheus","expr":"kube_pod_container_status_last_terminated_reason{namespace=\"backup\"} == 1"}]}`,
		`{"action":"conclude","hypotheses":[{"statement":"the backup job's container exits with an error","claims":[
			{"source":"prometheus","expr":"kube_job_failed{namespace=\"backup\"} > 0","expect":">= 1"},
			{"source":"prometheus","expr":"kube_pod_container_status_last_terminated_reason{namespace=\"backup\"} == 1","expect":"contains Error"}]}],
		  "conclusion":{"hypothesis":0,"cause":"the offsite backup job fails with an application error","category":"crash_loop_bad_config","confidence":0.6},
		  "excludes":["more memory: the exit reason is Error, not OOMKilled"],"fix":null}`,
	}}
	fb.D.Model = model

	r, err := b.Server.Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Errors) > 0 || len(r.Opened) != 1 || len(r.Reports) != 1 {
		t.Fatalf("report %+v", r)
	}
	var inc port.Incident
	for _, i := range store.inc {
		inc = i
	}
	d := inc.Diagnosis
	if inc.State != StateReportOnly || d == nil || d.By != "ai" || d.Conclusion == nil || !d.ReportOnly {
		t.Fatalf("incident %s, diagnosis %+v", inc.State, d)
	}
	if inc.Symptom.Kind != "job-failed" || inc.Symptom.Target.Name != "offsite-backup" {
		t.Fatalf("symptom %+v", inc.Symptom)
	}
	for _, h := range d.Hypotheses {
		for _, cl := range h.Claims {
			if !cl.Rechecked || !cl.Holds {
				t.Fatalf("claim %+v", cl)
			}
		}
	}
	if !strings.Contains(d.Reason, "不足") { // gate: no labeled samples
		t.Fatalf("gate reason %q", d.Reason)
	}
	for _, want := range []string{`QUERY LANGUAGE (source "prometheus"`, "INSTANT", `{"source":"prometheus","expr":"increase(`} {
		if !strings.Contains(model.system, want) {
			t.Errorf("system prompt lacks %q", want)
		}
	}
	// the alert's rule (GET /api/v1/rules) reached the model as its own document
	if !strings.Contains(model.first, "doc:alert_rule") || !strings.Contains(model.first, `kube_job_failed{job="kube-state-metrics"} > 0`) {
		t.Errorf("model did not get the alert rule:\n%s", model.first)
	}
	if strings.Contains(model.system, "metric:jvm_heap_used") {
		t.Error("system prompt still teaches the bundle language")
	}
	// queries ran at the diagnosis's evaluation time (design §4.2「证据的时刻」), not the incident start; the AI saw
	// series labels
	evalAt := contract.EvalAt(inc.Symptom)
	if evalAt.IsZero() || !evalAt.After(start) {
		t.Fatalf("eval_at %v (start %v)", evalAt, start)
	}
	fake.mu.Lock()
	n := 0
	for i, q := range fake.asked {
		if strings.Contains(q, "kube_job_failed") || strings.Contains(q, "last_terminated") {
			n++
			if fake.times[i] != fmt.Sprintf("%d.000", evalAt.Unix()) {
				t.Errorf("query %q at %s, want the evaluation time", q, fake.times[i])
			}
		}
	}
	fake.mu.Unlock()
	if n < 4 { // 2 investigation + 2 re-check
		t.Fatalf("AI queries %d", n)
	}
	md := read(t, r.Reports[0])
	for _, want := range []string{"AI（fake-model）", "contains Error", "| ✓ |", "准确率", "没有可落地的结构化修法", ".ai.json", `reason="Error"`} {
		if !strings.Contains(md, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	js, err := os.ReadFile(strings.TrimSuffix(r.Reports[0], ".md") + ".ai.json")
	if err != nil {
		t.Fatal(err)
	}
	var run struct{ Turns int }
	if json.Unmarshal(js, &run) != nil || run.Turns != 2 {
		t.Fatalf("ai.json %s", js[:min(len(js), 200)])
	}
	if len(ledger.got) != 1 || ledger.got[0].State != contract.OutcomeReportOnly || ledger.got[0].By != "ai" || ledger.got[0].Model != "fake-model" {
		t.Fatalf("ledger %+v", ledger.got)
	}
}

func TestReportOnlyConfigChecks(t *testing.T) {
	dir := t.TempDir()
	base := "sources:\n  prometheus: {type: prometheus, url: \"http://p\"}\nrules: [" + abs(t, "../../rules") + "]\n"
	for name, c := range map[string]string{
		"no reports":        "mode: report-only\n",
		"forge ledger":      "mode: report-only\nreports: r\nledger: {repo: someone/data}\n",
		"bad mode":          "mode: yolo\n",
		"ai without model":  "ai: {sources: [prometheus]}\n",
		"ai unknown source": "ai: {model: m, sources: [loki]}\n",
	} {
		p := filepath.Join(dir, "c.yaml")
		_ = os.WriteFile(p, []byte(base+c), 0o644)
		if _, err := LoadConfig(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	p := filepath.Join(dir, "c.yaml")
	_ = os.WriteFile(p, []byte(base+"mode: report-only\nreports: r\nledger: {repo: ./data}\n"), 0o644)
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	// report-only needs neither forge nor proposer
	if _, err := Build(c, Wiring{Store: func(*Config) (port.Store, error) { return newStore(), nil }}, nil); err != nil {
		t.Fatal(err)
	}
}
