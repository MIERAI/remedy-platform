package diagnose

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
)

// TestRuleMitigationRendered: the rollback rule's mitigation comes out of the diagnosis expanded from
// the recent-change labels, its verify marked as a mitigation; the root fix stays the L3 issue.
func TestRuleMitigationRendered(t *testing.T) {
	c := loadCase(t, "deploy-regression-api-5xx")
	e := &Engine{Rules: shipped(t), Sources: casesrc.NewSources(c), Gate: &fakeGate{ok: false}}
	d, err := e.Diagnose(context.Background(), c.Symptom)
	if err != nil {
		t.Fatal(err)
	}
	m := d.Mitigation
	if d.Rule != "deploy-regression-rollback" || m == nil || m.ReportOnly {
		t.Fatalf("%+v", d)
	}
	f := m.Fix
	if f.Plugin != "gitops" || f.Op != "rollback" || f.Fields["from"] != "8583a3a" || f.Fields["to"] != "1111111" || f.Fields["container"] != "api" {
		t.Fatalf("mitigation fix %+v", f)
	}
	if m.Verify == nil || !m.Verify.Mitigation || m.Verify.Within != "2h" || !strings.Contains(m.Verify.Query, `slo="storefront-api-availability"`) {
		t.Fatalf("mitigation verify %+v", m.Verify)
	}
	if !strings.Contains(m.Why, "1111111 换成 ghcr.io/example/storefront-api:8583a3a 之后 240 秒") {
		t.Fatalf("why %q", m.Why)
	}
	if d.Fix == nil || d.Fix.Plugin != "issue" || d.Conclusion.Layer != contract.L3Code {
		t.Fatalf("root fix %+v", d.Fix)
	}
}

// mitGate: a gate with a mitigation key.
type mitGate struct {
	fakeGate
	mok  bool
	mwhy string
	ops  []string
}

func (g *mitGate) AllowMitigation(_ context.Context, op, by string) (bool, string, error) {
	g.ops = append(g.ops, op+"/"+by)
	return g.mok, g.mwhy, nil
}

// TestAIMitigationGatedSeparately: an AI mitigation passes its own gate (keyed by op), independently of
// the root category's gate; without a mitigation gate (or without any gate) it is report-only.
func TestAIMitigationGatedSeparately(t *testing.T) {
	c := loadCase(t, "hotspot-high-cpu") // no rule matches
	mk := func() contract.Diagnosis {
		return contract.Diagnosis{Schema: contract.SchemaDiagnosis, By: "ai", Model: "m",
			Conclusion: &contract.Conclusion{Cause: "泄漏", Category: "memory_leak", Layer: contract.L3Code},
			Mitigation: &contract.Mitigation{Fix: contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "256Mi"}}}}
	}
	run := func(g Gate) contract.Diagnosis {
		e := &Engine{Rules: shipped(t), Sources: casesrc.NewSources(c), Fallback: fakeAI{d: mk()}, Gate: g}
		d, err := e.Diagnose(context.Background(), c.Symptom)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := run(nil); !d.Mitigation.ReportOnly {
		t.Fatalf("no gate: %+v", d.Mitigation)
	}
	if d := run(&fakeGate{ok: true}); !d.Mitigation.ReportOnly || !strings.Contains(d.Mitigation.Reason, "没有止血修法的准确率闸门") {
		t.Fatalf("gate without mitigation key: %+v", d.Mitigation)
	}
	g := &mitGate{fakeGate: fakeGate{ok: false, why: "L3 只出报告"}, mok: true}
	d := run(g)
	if !d.ReportOnly || d.Mitigation.ReportOnly || len(g.ops) != 1 || g.ops[0] != "gitops/set-resources/ai" {
		t.Fatalf("root report-only, mitigation allowed: %+v %+v %v", d, d.Mitigation, g.ops)
	}
	g = &mitGate{fakeGate: fakeGate{ok: true}, mok: false, mwhy: "止血 gitops/set-resources：样本 3 个"}
	if d := run(g); d.ReportOnly || !d.Mitigation.ReportOnly || !strings.Contains(d.Mitigation.Reason, "样本 3 个") {
		t.Fatalf("root allowed, mitigation refused: %+v %+v", d, d.Mitigation)
	}
}
