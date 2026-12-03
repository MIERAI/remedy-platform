package diagnose

import (
	"context"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/rule"
)

// TestShippedRulesAndCases: the product's rules/ against testdata/cases (design §4.1, M0 acceptance):
// every case's expectation holds, every rule has a hit and a no-hit case, and the set lints clean.
func TestShippedRulesAndCases(t *testing.T) {
	set, err := rule.LoadDir("../../rules")
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Rules) < 6 {
		t.Fatalf("want the 6 initial rules, got %d", len(set.Rules))
	}
	if lint := set.Lint(); len(lint) > 0 {
		t.Fatalf("lint: %v", lint)
	}
	cases, err := LoadCases("../../testdata/cases")
	if err != nil {
		t.Fatal(err)
	}
	var results []CaseResult
	for _, c := range cases {
		r := RunCase(context.Background(), set, c)
		if r.Err != nil {
			t.Errorf("%s: %v", c.ID, r.Err)
		} else if r.Failure != "" {
			t.Errorf("%s: %s", c.ID, r.Failure)
		}
		results = append(results, r)
	}
	for _, p := range Coverage(set, results) {
		t.Error(p)
	}
}
