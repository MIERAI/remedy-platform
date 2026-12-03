package rule

import "fmt"

// Lint reports rule-set problems that are not errors in a single rule. Today: two rules with the same
// priority whose `when` overlap (both could match one symptom, and a tie is a runtime error).
func (s *Set) Lint() []string {
	var out []string
	for i, a := range s.Rules {
		for _, b := range s.Rules[i+1:] {
			if a.Priority != b.Priority {
				continue
			}
			if overlap(a.When.Symptom, b.When.Symptom) && overlap(a.When.TargetKind, b.When.TargetKind) {
				out = append(out, fmt.Sprintf("%s 和 %s 可能同时命中(when 重叠)且 priority 都是 %d: 给其中一条改 priority", a.ID, b.ID, a.Priority))
			}
		}
	}
	return out
}

// overlap: empty = any.
func overlap(a, b []string) bool {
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
