package diagnose

import (
	"context"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// Stages run after no rule matched and before the fallback; abstaining stages (and none at all) leave the engine's
// result as before.
func TestStages(t *testing.T) {
	set, err := rule.NewSet(nil)
	if err != nil {
		t.Fatal(err)
	}
	s := contract.Symptom{ID: "s1", Kind: "custom", Target: contract.Target{Kind: "k8s-workload", Name: "api", Namespace: "ns"}}
	plain := &Engine{Rules: set}
	want, _, err := plain.Trace(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	abstain := &Engine{Rules: set, Stages: []func(contract.Symptom) (contract.Diagnosis, bool){
		func(contract.Symptom) (contract.Diagnosis, bool) { return contract.Diagnosis{ID: "x"}, false }}}
	got, _, err := abstain.Trace(context.Background(), s)
	if err != nil || got.ID != want.ID || got.Reason != want.Reason || got.Conclusion != nil {
		t.Fatalf("abstaining stage changed the result: %+v vs %+v", got, want)
	}
	conclude := &Engine{Rules: set, Stages: append(abstain.Stages, func(contract.Symptom) (contract.Diagnosis, bool) {
		return contract.Diagnosis{ID: "s1/rule/peer-diff", By: "rule", Rule: "peer-diff",
			Conclusion: &contract.Conclusion{Category: "config_drift", Layer: contract.L1Config}}, true
	})}
	got, _, err = conclude.Trace(context.Background(), s)
	if err != nil || got.Rule != "peer-diff" || got.At.IsZero() {
		t.Fatalf("%+v %v", got, err)
	}
}
