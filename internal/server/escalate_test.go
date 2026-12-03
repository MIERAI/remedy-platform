package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/port"
)

const escalateBase = `
mode: report-only
reports: reports
state: state
sources:
  prometheus: {type: prometheus, url: "%URL%"}
intake:
  alerts:
    source: prometheus
    presets: [ignore-meta, kube-prometheus]
ai:
  model: primary-model
  command: [/bin/false]
  timeout: 1m
  max_turns: 4
  sources: [prometheus]
`

const concludeJobError = `{"action":"conclude","hypotheses":[{"statement":"the backup job's container exits with an error","claims":[
	{"source":"prometheus","expr":"kube_job_failed{namespace=\"backup\"} > 0","expect":">= 1"},
	{"source":"prometheus","expr":"kube_pod_container_status_last_terminated_reason{namespace=\"backup\"} == 1","expect":"contains Error"}]}],
  "conclusion":{"hypothesis":0,"cause":"the offsite backup job fails with an application error","category":"crash_loop_bad_config","confidence":0.7},
  "excludes":["more memory: the exit reason is Error, not OOMKilled"],"fix":null}`

func loadCfg(t *testing.T, dir, yaml string) (*Config, error) {
	t.Helper()
	p := filepath.Join(dir, "remedy.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(p)
}

func TestEscalateConfig(t *testing.T) {
	dir := t.TempDir()
	base := strings.Replace(escalateBase, "%URL%", "http://p", 1)
	for name, c := range map[string]string{
		"no model":            "  escalate: {cloud_ok: true, max_per_day: 5, when: [unknown]}\n",
		"cloud without ok":    "  escalate: {model: claude-sonnet-5-5, max_per_day: 5, when: [unknown]}\n",
		"cloud without quota": "  escalate: {model: claude-sonnet-5-5, cloud_ok: true, when: [unknown]}\n",
		"claude cli local":    "  escalate: {model: claude-sonnet-5-5, local: true, when: [unknown]}\n",
		"no when":             "  escalate: {model: claude-sonnet-5-5, cloud_ok: true, max_per_day: 5}\n",
		"bad when":            "  escalate: {model: claude-sonnet-5-5, cloud_ok: true, max_per_day: 5, when: [always]}\n",
		"bad confidence":      "  escalate: {model: claude-sonnet-5-5, cloud_ok: true, max_per_day: 5, when: [low_confidence], min_confidence: 1.5}\n",
		"negative":            "  escalate: {model: claude-sonnet-5-5, cloud_ok: true, max_per_day: 5, when: [unknown], max_queries: -1}\n",
	} {
		if _, err := loadCfg(t, dir, base+c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// a local command needs neither cloud_ok nor a quota
	if _, err := loadCfg(t, dir, base+"  escalate: {model: qwen3.6:72b, command: [python3, x.py], local: true, when: [no_conclusion]}\n"); err != nil {
		t.Fatal(err)
	}
	c, err := loadCfg(t, dir, base+"  escalate: {model: claude-sonnet-5-5, cloud_ok: true, max_per_day: 3, budget: 2, when: [no_conclusion, unknown]}\n")
	if err != nil {
		t.Fatal(err)
	}
	fb, closeFn, err := c.BuildAI()
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	// per-model query caps: ai.max_queries stays the primary's default (16), the escalation model gets 24
	if fb.D.MaxQueries != 0 || fb.Escalate == nil || fb.Escalate.MaxQueries != 24 || fb.Escalate.MaxTurns != 4 {
		t.Fatalf("caps: primary %d, escalation %+v", fb.D.MaxQueries, fb.Escalate)
	}
	if fb.Escalate.Model.ID() != "claude-sonnet-5-5" || fb.EscalateMaxPerDay != 3 || len(fb.EscalatePolicy.When) != 2 {
		t.Fatalf("escalation %s / %d / %v", fb.Escalate.Model.ID(), fb.EscalateMaxPerDay, fb.EscalatePolicy)
	}
	c, _ = loadCfg(t, dir, base+"  max_queries: 10\n  escalate: {model: claude-sonnet-5-5, cloud_ok: true, max_per_day: 3, max_queries: 30, max_turns: 12, when: [unknown]}\n")
	fb, closeFn, err = c.BuildAI()
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if fb.D.MaxQueries != 10 || fb.Escalate.MaxQueries != 30 || fb.Escalate.MaxTurns != 12 {
		t.Fatalf("explicit caps: %d / %d / %d", fb.D.MaxQueries, fb.Escalate.MaxQueries, fb.Escalate.MaxTurns)
	}
}

// The serve wiring in report-only mode with escalation: the primary gives up, the escalation model
// concludes; the escalation's diagnosis is used, re-checked, gated by its own model, recorded in the
// ledger as its model's, and the report and .ai.json show both runs.
func TestReportOnlyEscalation(t *testing.T) {
	start := time.Date(2026, 11, 27, 19, 31, 27, 0, time.UTC)
	fake := &fakePromHTTP{t: t, start: start}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	dir := t.TempDir()
	c, err := loadCfg(t, dir, strings.Replace(escalateBase, "%URL%", srv.URL, 1)+
		"  escalate: {model: claude-sonnet-5-5, command: [/bin/false], cloud_ok: true, max_per_day: 1, when: [no_conclusion]}\n")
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
	fb := eng.Fallback.(*AIFallback)
	primary := &scriptedModel{id: "primary-model", replies: []string{`{"action":"give_up","reason":"no category fits the evidence"}`}}
	esc := &scriptedModel{id: "claude-sonnet-5-5", replies: []string{concludeJobError}}
	fb.D.Model, fb.Escalate.Model = primary, esc

	r, err := b.Server.Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Errors) > 0 || len(r.Reports) != 1 {
		t.Fatalf("report %+v", r)
	}
	var inc port.Incident
	for _, i := range store.inc {
		inc = i
	}
	d := inc.Diagnosis
	if d == nil || d.Model != "claude-sonnet-5-5" || d.Conclusion == nil || d.Conclusion.Category != "crash_loop_bad_config" || !d.ReportOnly {
		t.Fatalf("diagnosis %+v", d)
	}
	if !strings.Contains(d.Reason, "模型 claude-sonnet-5-5") || !strings.Contains(d.Reason, "不足") {
		t.Fatalf("gate not keyed by the escalation model: %q", d.Reason)
	}
	for _, h := range d.Hypotheses {
		for _, cl := range h.Claims {
			if !cl.Rechecked || !cl.Holds {
				t.Fatalf("claim not re-checked %+v", cl)
			}
		}
	}
	if len(ledger.got) != 1 || ledger.got[0].Model != "claude-sonnet-5-5" || ledger.got[0].By != "ai" {
		t.Fatalf("ledger %+v", ledger.got)
	}
	md := read(t, r.Reports[0])
	for _, want := range []string{"升级到第二个模型", "主模型 primary-model：没有结论", "no category fits", "`no_conclusion`",
		"升级模型 claude-sonnet-5-5：结论 `crash_loop_bad_config`", "采用升级模型的诊断", "合计费用", "AI（claude-sonnet-5-5）", "触发了升级"} {
		if !strings.Contains(md, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	js, err := os.ReadFile(strings.TrimSuffix(r.Reports[0], ".md") + ".ai.json")
	if err != nil {
		t.Fatal(err)
	}
	var run ai.Run
	if err := json.Unmarshal(js, &run); err != nil {
		t.Fatal(err)
	}
	x := run.Escalation
	if x == nil || x.Primary == nil || x.Primary.Diagnosis.Model != "primary-model" || run.Diagnosis.Model != "claude-sonnet-5-5" || x.Trigger != ai.WhenNoConclusion {
		t.Fatalf("ai.json escalation %+v", x)
	}
}

// The escalation model's own daily quota: once used up, the primary's diagnosis stands and the report
// says why; the primary's quota is separate.
func TestEscalationQuota(t *testing.T) {
	src := ai.SourceMap{"prometheus": constSource{}}
	newD := func(m port.Model) *ai.Diagnoser {
		return &ai.Diagnoser{Model: m, Sources: src, Allowed: []string{"prometheus"}}
	}
	day := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	primary := &scriptedModel{id: "qwen", replies: []string{`{"action":"give_up","reason":"a"}`, `{"action":"give_up","reason":"b"}`, `{"action":"give_up","reason":"c"}`}}
	esc := &scriptedModel{id: "sonnet"}
	fb := &AIFallback{D: newD(primary), MaxPerDay: 5, Escalate: newD(esc), EscalateMaxPerDay: 1,
		EscalatePolicy: ai.EscalationPolicy{When: []string{ai.WhenNoConclusion}}, Now: func() time.Time { return day }}
	s := contract.Symptom{ID: "s1", StartsAt: day}
	if _, err := fb.Diagnose(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if r := fb.Take("s1"); r.Escalation == nil || r.Escalation.Skipped != "" || r.Diagnosis.Model != "sonnet" {
		t.Fatalf("first escalation %+v", r.Escalation)
	}
	s.ID = "s2"
	if _, err := fb.Diagnose(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	r := fb.Take("s2")
	if r.Escalation == nil || !strings.Contains(r.Escalation.Skipped, "额度") || r.Diagnosis.Model != "qwen" {
		t.Fatalf("over quota %+v", r.Escalation)
	}
	if md := RenderReport(port.Incident{ID: "inc-x", Symptom: s, Diagnosis: &r.Diagnosis}, r); !strings.Contains(md, "没有用上") {
		t.Errorf("report does not say the escalation was skipped:\n%s", md)
	}
	// next day: the escalation quota is back
	day = day.Add(24 * time.Hour)
	s.ID = "s3"
	if _, err := fb.Diagnose(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if r := fb.Take("s3"); r.Escalation == nil || r.Escalation.Skipped != "" {
		t.Fatalf("next day %+v", r.Escalation)
	}
}

type constSource struct{}

func (constSource) Name() string { return "prometheus" }
func (constSource) Query(context.Context, port.Query) (port.Result, error) {
	return port.Result{}, nil
}
