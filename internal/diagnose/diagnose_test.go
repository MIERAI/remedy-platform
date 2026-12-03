package diagnose

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
)

func shipped(t *testing.T) *rule.Set {
	t.Helper()
	set, err := rule.LoadDir("../../rules")
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func loadCase(t *testing.T, id string) *contract.Case {
	t.Helper()
	c, err := LoadCase(filepath.Join("../../testdata/cases", id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRuleDiagnosisShape(t *testing.T) {
	c := loadCase(t, "hotspot-row-lock-flash-sale")
	r := RunCase(context.Background(), shipped(t), c)
	if !r.OK() {
		t.Fatal(r.Err, r.Failure)
	}
	d := r.Diagnosis
	if d.Schema != contract.SchemaDiagnosis || d.By != "rule" || d.Rule != "hotspot-row-lock" || d.ReportOnly {
		t.Fatalf("diagnosis: %+v", d)
	}
	if d.Fix == nil || d.Fix.File != "design/inventory/AdjustStock.yaml" || d.Fix.Path != "同时抢" || d.Fix.Value != "是" || d.Fix.Plugin != "api-factory" {
		t.Fatalf("fix: %+v", d.Fix)
	}
	if d.Verify == nil || d.Verify.Expect != "< 0.5" || d.Verify.Within != "7d" || !strings.Contains(d.Verify.Query, `procedure="/inventory.v1.InventoryService/AdjustStock"`) {
		t.Fatalf("verify: %+v", d.Verify)
	}
	if len(d.Excludes) != 1 || d.Excludes[0] != "L1-scale-out" {
		t.Fatalf("excludes: %v", d.Excludes)
	}
	h := d.Hypotheses[0]
	if !h.Accepted || len(h.Claims) != 5 {
		t.Fatalf("hypothesis: %+v", h)
	}
	for _, cl := range h.Claims {
		if !cl.Rechecked || cl.Evidence.Value == nil {
			t.Fatalf("claim: %+v", cl)
		}
		if cl.Evidence.Name == "cpu_ratio" && (cl.Expect != "cpu_ratio < 0.7" || !cl.Holds) {
			t.Fatalf("cpu claim: %+v", cl)
		}
	}
	// load-beyond-default also matched (p99 2.0 > 2 × 0.5) but lost on priority.
	var load *RuleResult
	for i := range r.Rules {
		if r.Rules[i].Rule == "load-beyond-default" {
			load = &r.Rules[i]
		}
	}
	if load == nil || !load.Matched {
		t.Fatalf("load-beyond-default should also match here: %+v", load)
	}
}

func TestSetLoadFieldsFilled(t *testing.T) {
	r := RunCase(context.Background(), shipped(t), loadCase(t, "load-beyond-default-catalog"))
	if !r.OK() {
		t.Fatal(r.Err, r.Failure)
	}
	f := r.Diagnosis.Fix
	if f.Op != rule.OpSetLoad || f.Fields[rule.FieldQPS] != 180.0 || f.Fields[rule.FieldP99Seconds] != 0.45 || f.Path != "负载" {
		t.Fatalf("fix: %+v", f)
	}
	if f.Fields[rule.FieldQPSEvidence] != "qps_observed" {
		t.Fatalf("evidence names kept: %+v", f.Fields)
	}
}

func TestNeedsHumanAndL0(t *testing.T) {
	r := RunCase(context.Background(), shipped(t), loadCase(t, "write-rule-missing-quantity"))
	f := r.Diagnosis.Fix
	if f == nil || strings.Join(f.NeedsHuman, ",") != "情况,结果" || f.Fields["table"] != "stock" || f.Fields["constraint"] != "stock_quantity_check" {
		t.Fatalf("fix: %+v", f)
	}
	r = RunCase(context.Background(), shipped(t), loadCase(t, "external-github-pages"))
	if r.Diagnosis.Fix != nil || r.Diagnosis.Conclusion.Layer != contract.L0NoFix {
		t.Fatalf("L0: %+v", r.Diagnosis)
	}
}

func TestNoMatchReason(t *testing.T) {
	r := RunCase(context.Background(), shipped(t), loadCase(t, "hotspot-high-cpu"))
	d := r.Diagnosis
	if d.Conclusion != nil || !d.ReportOnly || !strings.Contains(d.Reason, "条件不成立: cpu_ratio < 0.7") {
		t.Fatalf("diagnosis: %+v", d)
	}
}

func TestDriftIsAnError(t *testing.T) {
	c := loadCase(t, "write-rule-missing-quantity")
	rec := c.Recorded["rejected_1h"]
	rec.Query = strings.Replace(rec.Query, "[1h]", "[2h]", 1)
	c.Recorded["rejected_1h"] = rec
	r := RunCase(context.Background(), shipped(t), c)
	if r.Err == nil || !strings.Contains(r.Err.Error(), "differs") {
		t.Fatalf("want drift error, got %v", r.Err)
	}
}

func TestTemplateErrorDisqualifiesRule(t *testing.T) {
	c := loadCase(t, "write-rule-missing-quantity")
	delete(c.Symptom.Target.Labels, "design_file")
	r := RunCase(context.Background(), shipped(t), c)
	if r.Err != nil || r.Diagnosis.Conclusion != nil || !strings.Contains(r.Diagnosis.Reason, "design_file") {
		t.Fatalf("got %+v err=%v", r.Diagnosis, r.Err)
	}
}

const tieRule = `
schema: rule/v1
id: %s
category: c
when: { symptom: [write-rejected] }
evidence: [ { name: x, source: prometheus, query: 'sum(increase(write_rejected_total{table="$label_table",constraint="$label_constraint"}[1h]))' } ]
match: x > 0
cause: c
layer: L0
`

func TestPriorityTieIsAnError(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{"a", "b"} {
		os.WriteFile(filepath.Join(dir, id+".yaml"), []byte(strings.Replace(tieRule, "%s", id, 1)), 0o644)
	}
	set, err := rule.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := loadCase(t, "write-rule-missing-quantity")
	c.Recorded = map[string]contract.Recorded{"x": {Source: "prometheus", Value: c.Recorded["rejected_1h"].Value}}
	r := RunCase(context.Background(), set, c)
	if r.Err == nil || !strings.Contains(r.Err.Error(), "same priority") {
		t.Fatalf("want tie error, got %v", r.Err)
	}
}

type fakeAI struct {
	d   contract.Diagnosis
	err error
}

func (f fakeAI) Diagnose(context.Context, contract.Symptom) (contract.Diagnosis, error) {
	return f.d, f.err
}

type fakeGate struct {
	ok  bool
	why string
	err error
	got []string
}

func (g *fakeGate) Allow(_ context.Context, cat string, l contract.Layer, by string) (bool, string, error) {
	g.got = append(g.got, cat+"/"+string(l)+"/"+by)
	return g.ok, g.why, g.err
}

func TestFallbackAndGate(t *testing.T) {
	c := loadCase(t, "hotspot-high-cpu")
	ai := contract.Diagnosis{Schema: contract.SchemaDiagnosis, By: "ai", Model: "m",
		Conclusion: &contract.Conclusion{Cause: "CPU 不够", Category: "cpu-saturation", Layer: contract.L1Config, Confidence: 0.8},
		Fix:        &contract.FixSpec{Plugin: "gitops", Op: "set"}}
	run := func(fb port.Diagnoser, g Gate) contract.Diagnosis {
		e := &Engine{Rules: shipped(t), Sources: casesrc.NewSources(c), Fallback: fb, Gate: g}
		d, err := e.Diagnose(context.Background(), c.Symptom)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	// No gate configured → report only.
	if d := run(fakeAI{d: ai}, nil); !d.ReportOnly || d.By != "ai" {
		t.Fatalf("no gate: %+v", d)
	}
	g := &fakeGate{ok: false, why: "cpu-saturation 准确率 80% < 90%"}
	if d := run(fakeAI{d: ai}, g); !d.ReportOnly || !strings.Contains(d.Reason, "80%") || g.got[0] != "cpu-saturation/L1/ai" {
		t.Fatalf("gate refuse: %+v %v", d, g.got)
	}
	if d := run(fakeAI{d: ai}, &fakeGate{ok: true}); d.ReportOnly {
		t.Fatalf("gate allow: %+v", d)
	}
	if d := run(fakeAI{d: ai}, &fakeGate{err: errors.New("ledger down")}); !d.ReportOnly || !strings.Contains(d.Reason, "ledger down") {
		t.Fatalf("gate error: %+v", d)
	}
	// A fallback claiming to be a rule is still gated.
	fake := ai
	fake.By = "rule"
	if d := run(fakeAI{d: fake}, nil); !d.ReportOnly {
		t.Fatalf("fallback must always be gated: %+v", d)
	}
	e := &Engine{Rules: shipped(t), Sources: casesrc.NewSources(c), Fallback: fakeAI{err: errors.New("boom")}}
	if _, err := e.Diagnose(context.Background(), c.Symptom); err == nil {
		t.Fatal("fallback error must surface")
	}
	// Rule diagnoses are not gated.
	hit := loadCase(t, "hotspot-row-lock-flash-sale")
	g = &fakeGate{ok: false}
	e = &Engine{Rules: shipped(t), Sources: casesrc.NewSources(hit), Fallback: fakeAI{d: ai}, Gate: g}
	d, err := e.Diagnose(context.Background(), hit.Symptom)
	if err != nil || d.ReportOnly || len(g.got) != 0 || d.By != "rule" {
		t.Fatalf("rule diagnosis gated: %+v %v", d, g.got)
	}
}

type countingSource struct {
	n   int
	err error
}

func (s *countingSource) Name() string { return "prometheus" }
func (s *countingSource) Query(context.Context, port.Query) (port.Result, error) {
	s.n++
	v := 0.0
	return port.Result{Value: &v}, s.err
}

type reg struct{ s port.Source }

func (r reg) Get(name string) (port.Source, bool) {
	if name == "prometheus" {
		return r.s, true
	}
	return nil, false
}

func TestSourceErrorAbortsAndQueriesAreCached(t *testing.T) {
	c := loadCase(t, "hotspot-row-lock-flash-sale")
	src := &countingSource{err: errors.New("timeout")}
	e := &Engine{Rules: shipped(t), Sources: reg{src}}
	if _, err := e.Diagnose(context.Background(), c.Symptom); err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("want source error, got %v", err)
	}
	src = &countingSource{}
	e = &Engine{Rules: shipped(t), Sources: reg{src}}
	if _, err := e.Diagnose(context.Background(), c.Symptom); err != nil {
		t.Fatal(err)
	}
	if src.n != 7 { // 5 hotspot-row-lock + 2 load-beyond-default (literals are not queried)
		t.Fatalf("queries: %d", src.n)
	}
}
