package learn

import (
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// Priority ties. Two rules whose `when` overlap and whose priority is the same can both match one symptom, and a tie
// is a runtime error of the engine (rule.Set.Lint). A draft is validated alone, and the model is told to use priority
// 10, so drafts of one run (and an existing rule at 10) would tie. A valid draft therefore gets the nearest priority
// at or below its own that ties with no existing rule and no draft proposed earlier in the run — below, so an existing
// rule keeps winning where both match. Mechanical, no model call; the PR shows the priority it ships with.

// freePriority: the priority r ships with, given the existing rules and the drafts proposed before it in this run.
func freePriority(r contract.Rule, set *rule.Set, earlier []contract.Rule) int {
	taken := map[int]bool{}
	note := func(o contract.Rule) {
		if o.ID != r.ID && overlaps(r.When, o.When) {
			taken[o.Priority] = true
		}
	}
	if set != nil {
		for _, c := range set.Rules {
			note(c.Rule)
		}
	}
	for _, o := range earlier {
		note(o)
	}
	p := r.Priority
	for taken[p] {
		p--
	}
	return p
}

// overlaps: both `when`s can hold for one symptom (rule.Set.Lint's test: symptom kinds and target kinds, empty = any).
func overlaps(a, b contract.RuleWhen) bool {
	return anyCommon(a.Symptom, b.Symptom) && anyCommon(a.TargetKind, b.TargetKind)
}

func anyCommon(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}
