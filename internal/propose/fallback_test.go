package propose

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

var revertFix = contract.FixSpec{Plugin: "gitops", Op: "revert-change", Fields: map[string]any{}}

// alertSymptom: an alert-born symptom of a Kubernetes workload (the shape of a zoo SLO burn alert).
func alertSymptom() contract.Symptom {
	s := gitopsSymptom()
	s.Source = "prometheus-alerts"
	s.Labels = map[string]string{"alertname": "ErrorBudgetBurn", "namespace": "storefront-prod", "slo": "api-availability", "workload": "api"}
	return s
}

var fallback = &contract.VerifySpec{Source: "prometheus", Within: "3d", Hold: "6h"}

// verify.fallback: a proposal no default reaches gets the triggering alert's recovery; off, without an alert, or for a
// target the health check does not look at, nothing changes (no verify: report-only).
func TestDefaultVerifyFallback(t *testing.T) {
	const want = `max(ALERTS{alertname="ErrorBudgetBurn",alertstate="firing",namespace="storefront-prod",slo="api-availability"}) or vector(0)`
	p := &contract.Proposal{Category: "config_regression", Where: "dependency", Change: revertFix}
	if err := DefaultVerifyFallback(p, alertSymptom(), exampleDefaults, false, fallback); err != nil || p.Verify == nil {
		t.Fatalf("fallback on: %+v %v", p.Verify, err)
	}
	if v := *p.Verify; v.Query != want || v.Expect != "== 0" || v.Source != "prometheus" || v.Within != "3d" || v.Hold != "6h" || v.Mitigation || v.Cause != nil {
		t.Errorf("spec %+v", v)
	}

	nonK8s := alertSymptom()
	nonK8s.Target.Kind = "site"
	noAlert := gitopsSymptom()
	for name, c := range map[string]struct {
		s  contract.Symptom
		fb *contract.VerifySpec
	}{"off": {alertSymptom(), nil}, "not alert-born": {noAlert, fallback}, "not a workload": {nonK8s, fallback}} {
		p := &contract.Proposal{Category: "config_regression", Where: "dependency", Change: revertFix}
		if err := DefaultVerifyFallback(p, c.s, exampleDefaults, false, c.fb); err != nil || p.Verify != nil {
			t.Errorf("%s: %+v %v", name, p.Verify, err)
		}
	}

	// a default of the category (or borrowed by its 1.1 name / where) wins over the fallback
	p = &contract.Proposal{Category: "config_regression", Where: "probe", Change: revertFix}
	if err := DefaultVerifyFallback(p, alertSymptom(), exampleDefaults, false, fallback); err != nil || p.Verify == nil || !strings.Contains(p.Verify.Query, "restarts") {
		t.Errorf("default must win: %+v %v", p.Verify, err)
	}
	// the memory_leak mitigation mark applies to the fallback too
	p = &contract.Proposal{Category: "memory_leak", Change: contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "256Mi"}}}
	if err := DefaultVerifyFallback(p, alertSymptom(), nil, false, fallback); err != nil || p.Verify == nil || !p.Verify.Mitigation {
		t.Errorf("memory_leak: %+v %v", p.Verify, err)
	}
}

// Through the proposer: off = report-only "no verify" as before; on = a PR whose body carries the generic check.
func TestFallbackOpensPR(t *testing.T) {
	d := gitopsDiagnosis("observability_gap", probeFix, nil) // a category without a default in exampleDefaults
	d.Conclusion.Layer = contract.L1Config
	p, f := scopeProposer(t, exampleDefaults)
	r, err := p.Handle(context.Background(), Input{Incident: "inc-1", Symptom: alertSymptom(), Diagnosis: d})
	if err != nil || r.Action == ActionOpen || len(f.opened) != 0 {
		t.Fatalf("off: %+v %v", r, err)
	}
	p, f = scopeProposer(t, exampleDefaults)
	p.FallbackVerify = fallback
	r, err = p.Handle(context.Background(), Input{Incident: "inc-2", Symptom: alertSymptom(), Diagnosis: d})
	if err != nil || r.Action != ActionOpen || len(f.opened) != 1 || !strings.Contains(f.opened[0], "ErrorBudgetBurn") {
		t.Fatalf("on: %+v %v %v", r, err, f.opened)
	}
}
