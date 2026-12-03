package rule

import (
	"math"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/expr-lang/expr"
)

// MatchResult: the outcome of evaluating a rule's match on evidence values.
type MatchResult struct {
	Matched bool
	Reason  string // why it did not match (missing evidence, evaluation error, condition false)
	// Claims: per evidence name, the condition it is expected to satisfy (the top-level conjunct of
	// match that refers to it alone; "" if none) and whether it holds.
	Claims map[string]ClaimResult
}

type ClaimResult struct {
	Expect string
	Holds  bool
}

// Eval evaluates the rule. values holds one entry per evidence name; nil or NaN = missing, and a rule
// with any missing evidence does not match (every evidence of a rule is required).
//
// Claims: each evidence's Expect is the conjunction of the top-level conjuncts of match that refer to
// it (a conjunct that refers to several evidences, e.g. an or-group, appears under each of them), and
// Holds says whether that conjunction is true.
func (c *Compiled) Eval(values map[string]*float64, labels map[string]string) MatchResult {
	res := MatchResult{Claims: map[string]ClaimResult{}}
	if labels == nil {
		labels = map[string]string{}
	}
	env := map[string]any{LabelEnv: labels}
	var missing []string
	for _, e := range c.Evidence {
		v := values[e.Name]
		if v == nil || math.IsNaN(*v) {
			missing = append(missing, e.Name)
			continue
		}
		env[e.Name] = *v
	}
	if len(missing) > 0 {
		for _, e := range c.Evidence {
			res.Claims[e.Name] = ClaimResult{Expect: joinText(c.expectFor(e.Name))}
		}
		sort.Strings(missing)
		res.Reason = i18n.T("rm.missing") + strings.Join(missing, ", ")
		return res
	}
	holds := make([]bool, len(c.conjuncts))
	for i, cj := range c.conjuncts {
		out, err := expr.Run(cj.program, env)
		b, _ := out.(bool)
		holds[i] = err == nil && b
	}
	for _, e := range c.Evidence {
		cr := ClaimResult{Holds: true}
		var texts []string
		for i, cj := range c.conjuncts {
			if cj.evidence[e.Name] {
				texts = append(texts, cj.text)
				cr.Holds = cr.Holds && holds[i]
			}
		}
		cr.Expect = strings.Join(texts, " && ")
		res.Claims[e.Name] = cr
	}
	out, err := expr.Run(c.program, env)
	if err != nil {
		res.Reason = i18n.T("rm.eval-error", err)
		return res
	}
	if b, _ := out.(bool); b {
		res.Matched = true
		return res
	}
	var failed []string
	for i, cj := range c.conjuncts {
		if !holds[i] {
			failed = append(failed, cj.text)
		}
	}
	if len(failed) == 0 {
		failed = []string{c.Match}
	}
	res.Reason = i18n.T("rm.failed") + strings.Join(failed, "; ")
	return res
}
