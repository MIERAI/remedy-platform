package diagnose

import (
	"context"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/pipeline"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

const shadowRules = `schema: rule/v1
id: rule-x
category: network_issue
when: {symptom: [availability-burn]}
evidence: [{name: v, source: literal, query: '1'}]
match: v == 1
cause: "x"
layer: L1
priority: 9
manual: "x"
---
schema: rule/v1
id: rule-y
category: network_issue
when: {symptom: [availability-burn]}
evidence: [{name: v, source: literal, query: '1'}]
match: v == 1
cause: "y"
layer: L1
priority: 5
manual: "y"
`

// Two active rules match, X above Y. Off: X. X demoted: Y, X not evaluated, nothing recorded. X shadow: Y, and X's
// match recorded on the diagnosis. Y shadow: X, nothing recorded (Y would not have won). Both shadow: no conclusion,
// both recorded.
func TestRuleStageChoosesActive(t *testing.T) {
	cs, err := rule.Parse([]byte(shadowRules), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	set, err := rule.NewSet(cs)
	if err != nil {
		t.Fatal(err)
	}
	s := contract.Symptom{ID: "s", Kind: "availability-burn"}
	run := func(st map[string]string) (contract.Diagnosis, []RuleResult) {
		e := &Engine{Rules: set}
		if st != nil {
			e.Arbitration.Status = func(d contract.Diagnosis) (string, string) { return d.Rule + "@1", st[d.Rule] }
		}
		d, rs, err := e.Trace(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		return d, rs
	}
	shadows := func(d contract.Diagnosis) string {
		out := ""
		for _, x := range d.Shadow {
			out += x.Entry + "(" + x.Category + ");"
		}
		return out
	}
	for name, tc := range map[string]struct {
		st           map[string]string
		rule, shadow string
	}{
		"off":         {nil, "rule-x", ""},
		"all active":  {map[string]string{}, "rule-x", ""},
		"x demoted":   {map[string]string{"rule-x": pipeline.EntryDemoted}, "rule-y", ""},
		"x shadow":    {map[string]string{"rule-x": pipeline.EntryShadow}, "rule-y", "rule-x@1(network_issue);"},
		"y shadow":    {map[string]string{"rule-y": pipeline.EntryShadow}, "rule-x", ""},
		"both shadow": {map[string]string{"rule-x": pipeline.EntryShadow, "rule-y": pipeline.EntryShadow}, "", "rule-x@1(network_issue);rule-y@1(network_issue);"},
	} {
		d, rs := run(tc.st)
		got := ""
		if d.Conclusion != nil {
			got = d.Rule
		}
		if got != tc.rule || shadows(d) != tc.shadow {
			t.Errorf("%s: concluded %q shadow %q; want %q %q", name, got, shadows(d), tc.rule, tc.shadow)
		}
		if name == "x demoted" && (rs[0].Rule != "rule-x" || rs[0].Applicable || rs[0].Evidence != nil) {
			t.Errorf("demoted rule evaluated: %+v", rs[0])
		}
	}
}
