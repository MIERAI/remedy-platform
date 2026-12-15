package verify

import "testing"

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
