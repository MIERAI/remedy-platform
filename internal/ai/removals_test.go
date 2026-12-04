package ai

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestResyncRemovals(t *testing.T) {
	s := contract.Symptom{Target: contract.Target{Labels: map[string]string{labelDriftKind: "Deployment", labelDriftName: "user-service",
		labelDriftUndeclared: "nodeSelector"}}}
	d := contract.Diagnosis{Fix: &contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"kind": "Deployment", "name": "user-service"}}}
	orig := d.Fix
	if !ResyncRemovals(&d, s) || d.Fix.Fields["remove"] != "nodeSelector" || orig.Fields["remove"] != nil {
		t.Fatalf("%+v", d.Fix)
	}
	// another object, no undeclared fields, another op: unchanged
	for _, c := range []struct {
		fix    contract.FixSpec
		labels map[string]string
	}{
		{contract.FixSpec{Op: "resync", Fields: map[string]any{"kind": "Deployment", "name": "other"}}, s.Target.Labels},
		{contract.FixSpec{Op: "resync", Fields: map[string]any{"kind": "Deployment", "name": "user-service"}}, map[string]string{labelDriftKind: "Deployment", labelDriftName: "user-service"}},
		{contract.FixSpec{Op: "rollback"}, s.Target.Labels},
	} {
		f := c.fix
		d := contract.Diagnosis{Fix: &f}
		if ResyncRemovals(&d, contract.Symptom{Target: contract.Target{Labels: c.labels}}) {
			t.Errorf("%+v changed", c.fix)
		}
	}
}
