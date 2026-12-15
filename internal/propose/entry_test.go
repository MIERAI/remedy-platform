package propose

import "testing"

// The proposal's diagnosis reference carries the knowledge entry; the proposal id does not depend on it.
func TestProposalEntry(t *testing.T) {
	d := diagnosisA(0.93)
	a, err := Build("inc-1", symptomA("/r"), d, nil, t0)
	if err != nil {
		t.Fatal(err)
	}
	d.Entry = "hotspot-row-lock@1"
	b, err := Build("inc-1", symptomA("/r"), d, nil, t0)
	if err != nil {
		t.Fatal(err)
	}
	if a.Diagnosis.Entry != "" || b.Diagnosis.Entry != "hotspot-row-lock@1" || a.ID != b.ID {
		t.Fatalf("a %q %s, b %q %s", a.Diagnosis.Entry, a.ID, b.Diagnosis.Entry, b.ID)
	}
}
