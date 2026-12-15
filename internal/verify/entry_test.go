package verify

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// The verifier's outcome carries the proposal's knowledge entry (contract 1.3).
func TestOutcomeEntry(t *testing.T) {
	v, _, c := setup(f(0))
	inc := incident()
	inc.Proposal.Diagnosis.Entry = "hotspot-row-lock@1"
	if o := v.outcome(inc, "resolved", c.now(), nil, ""); o.Entry != "hotspot-row-lock@1" {
		t.Fatalf("entry %q", o.Entry)
	}
	inc.Proposal = nil
	if o := v.outcome(inc, "resolved", c.now(), nil, ""); o.Entry != "" {
		t.Fatalf("entry without proposal %q", o.Entry)
	}
}

// The verifier's outcome carries the diagnosis's shadow conclusions (contract 1.4); none without a diagnosis.
func TestOutcomeShadow(t *testing.T) {
	v, _, c := setup(f(0))
	inc := incident()
	if o := v.outcome(inc, "resolved", c.now(), nil, ""); o.Shadow != nil {
		t.Fatalf("shadow without diagnosis %+v", o.Shadow)
	}
	inc.Diagnosis = &contract.Diagnosis{Shadow: []contract.Shadow{{Entry: "drift-resync@1", Fix: "gitops/resync"}}}
	if o := v.outcome(inc, "resolved", c.now(), nil, ""); len(o.Shadow) != 1 || o.Shadow[0].Entry != "drift-resync@1" {
		t.Fatalf("shadow %+v", o.Shadow)
	}
}
