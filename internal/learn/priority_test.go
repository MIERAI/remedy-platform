package learn

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// TestFreePriority: a draft at a priority an overlapping existing rule or an earlier draft of the run holds moves to
// the nearest free one below; a rule whose `when` cannot overlap does not take a priority.
func TestFreePriority(t *testing.T) {
	k8s := contract.RuleWhen{TargetKind: []string{"k8s-workload"}}
	existing := contract.Rule{Schema: "rule/v1", ID: "old", Category: "cpu_saturation", When: k8s,
		Evidence: []contract.RuleEvidence{{Name: "x", Source: "literal", Query: "1"}}, Match: "x >= 1", Cause: "c",
		Layer: contract.L1Config, Manual: "m", Priority: 10}
	c, err := rule.Compile(existing)
	if err != nil {
		t.Fatal(err)
	}
	set, err := rule.NewSet([]*rule.Compiled{c})
	if err != nil {
		t.Fatal(err)
	}
	draft := contract.Rule{ID: "new", When: k8s, Priority: 10}
	if p := freePriority(draft, set, nil); p != 9 {
		t.Fatalf("tie with an existing rule: %d, want 9", p)
	}
	if p := freePriority(draft, set, []contract.Rule{{ID: "a", When: k8s, Priority: 9}, {ID: "b", When: k8s, Priority: 8}}); p != 7 {
		t.Fatalf("ties with earlier drafts: %d, want 7", p)
	}
	other := contract.Rule{ID: "new", When: contract.RuleWhen{TargetKind: []string{"api"}}, Priority: 10}
	if p := freePriority(other, set, nil); p != 10 {
		t.Fatalf("no overlap: %d, want 10", p)
	}
}
