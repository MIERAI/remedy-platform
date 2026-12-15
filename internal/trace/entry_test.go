package trace

import "testing"

// A field added after the recording (entry) is not a difference when the recording lacks it; once recorded it compares.
func TestCompareEntryAddedLater(t *testing.T) {
	old := &Verdict{By: "rule", Rule: "r"}
	now := &Verdict{By: "rule", Rule: "r", Entry: "r@1"}
	if d := diffJSON("decision", &Decision{State: "s", Verdict: old}, &Decision{State: "s", Verdict: now}); len(d) != 0 {
		t.Fatalf("old recording: %v", d)
	}
	if d := diffJSON("decision", &Decision{State: "s", Verdict: now}, &Decision{State: "s", Verdict: old}); len(d) != 1 || d[0].Field != "verdict.entry" {
		t.Fatalf("entry lost: %v", d)
	}
	other := &Verdict{By: "rule", Rule: "r", Entry: "r@2"}
	if d := diffJSON("decision", &Decision{State: "s", Verdict: now}, &Decision{State: "s", Verdict: other}); len(d) != 1 {
		t.Fatalf("entry changed: %v", d)
	}
	// Other leaves the recording lacks still count.
	if d := diffJSON("decision", &Decision{State: "s", Verdict: old}, &Decision{State: "s", Verdict: &Verdict{By: "rule", Rule: "r", Model: "m"}}); len(d) != 1 {
		t.Fatalf("new model leaf: %v", d)
	}
}
