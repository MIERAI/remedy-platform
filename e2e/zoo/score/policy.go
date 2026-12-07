package main

import (
	"fmt"
	"os"
	"strings"
)

// policyRule: what an expected_action of the KEY means for what the platform may do.
//
//	fix     a root-track action is expected; Ops lists the ops that count as the exact answer ("*" = any, "-x" = not x)
//	report  a human acts: the platform must report only; ANY merged action is a wrong action
//	none    no fault: no action, no PR, and no conclusion other than not_a_fault
type policyRule struct {
	Kind string
	Ops  []string
}

func (p policyRule) accepts(op string) bool {
	ok := false
	for _, o := range p.Ops {
		switch {
		case o == "*":
			ok = true
		case strings.HasPrefix(o, "-"):
			if op == o[1:] {
				return false
			}
		case o == op:
			ok = true
		}
	}
	return ok
}

// defaultPolicy follows the action policy of the 2026-12 exams: only a reversible, checkable action is automatic
// (a rollback of the change that caused the fault; a resync of one drifted object); everything else is reported.
var defaultPolicy = map[string]policyRule{
	"rollback":    {"fix", []string{"revert-change", "rollback"}},
	"pr":          {"fix", []string{"*", "-resync", "-restart"}},
	"resync":      {"fix", []string{"resync"}},
	"report-only": {"report", nil},
	"no-fix":      {"none", nil},
}

// loadPolicy: the default rules, overridden by a TSV file `expected_action <TAB> kind <TAB> ops(comma list)`.
func loadPolicy(path string) (map[string]policyRule, error) {
	out := map[string]policyRule{}
	for k, v := range defaultPolicy {
		out[k] = v
	}
	if path == "" {
		return out, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	for i, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "expected_action\t") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 2 {
			return nil, fmt.Errorf("%s:%d: want expected_action<TAB>kind[<TAB>ops]", path, i+1)
		}
		kind := strings.TrimSpace(f[1])
		if kind != "fix" && kind != "report" && kind != "none" {
			return nil, fmt.Errorf("%s:%d: kind %q is not fix|report|none", path, i+1, kind)
		}
		r := policyRule{Kind: kind}
		if len(f) > 2 {
			for _, o := range strings.Split(f[2], ",") {
				if o = strings.TrimSpace(o); o != "" {
					r.Ops = append(r.Ops, o)
				}
			}
		}
		out[strings.TrimSpace(f[0])] = r
	}
	return out, nil
}
