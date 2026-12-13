package decide

import (
	"fmt"
	"strconv"
	"strings"
)

// Actions an allow-list (AllowPolicy) names.
const (
	// ActionRevert: the platform's revert of the repository commit (Decide's Revert).
	ActionRevert = "revert"
	// ActionFix: a fix the conclusion brings (a category's fix, a model-filled template, a platform fix) that Decide
	// keeps.
	ActionFix = "fix"
)

// AllowPolicy: the operator's allow-list of actions (action_policy.allow). Decide reads it after its axis rules: an
// action the policy does not allow — not listed for the conclusion's category / where, a confidence below the
// threshold, a fix with fields only a human may fill — becomes report-only. nil = off: Decide as before. It is
// configuration of the platform, never something a scenario or an answer key says.
type AllowPolicy struct {
	// MinConfidence: a conclusion with a confidence (AI) below this is report-only (0 = no threshold). Conclusions
	// without a confidence (rules) are not held to it.
	MinConfidence float64
	// NeedsHuman: a fix that names fields a human must fill (FixSpec.NeedsHuman) is report-only.
	NeedsHuman bool
	// Rules: the first rule whose category / where match decides which actions are allowed (Actions; empty = none:
	// report-only). An empty Category or Where matches any.
	Rules []AllowRule
	// Default: the actions allowed when no rule matches; nil = every action.
	Default []string
}

// AllowRule: one row of the allow-list.
type AllowRule struct {
	Category string   `yaml:"category,omitempty"`
	Where    string   `yaml:"where,omitempty"`
	Actions  []string `yaml:"actions"`
}

// Validate: known actions, wheres that exist, a threshold in [0, 1].
func (p *AllowPolicy) Validate() error {
	if p == nil {
		return nil
	}
	if p.MinConfidence < 0 || p.MinConfidence > 1 {
		return fmt.Errorf("action_policy.allow.min_confidence %g: want 0..1", p.MinConfidence)
	}
	check := func(where string, acts []string) error {
		for _, a := range acts {
			if a != ActionRevert && a != ActionFix {
				return fmt.Errorf("action_policy.allow%s: unknown action %q (%s | %s)", where, a, ActionRevert, ActionFix)
			}
		}
		return nil
	}
	for i, r := range p.Rules {
		if r.Where != "" && !ValidWhere(r.Where) {
			return fmt.Errorf("action_policy.allow.rules[%d]: unknown where %q", i, r.Where)
		}
		if r.Category == "" && r.Where == "" {
			return fmt.Errorf("action_policy.allow.rules[%d]: needs a category or a where", i)
		}
		if err := check(fmt.Sprintf(".rules[%d]", i), r.Actions); err != nil {
			return err
		}
	}
	return check(".default", p.Default)
}

// allowed: the actions the policy allows for a conclusion, and the rule that decided ("" = the default).
func (p *AllowPolicy) allowed(category string, w Where) (acts []string, all bool, rule string) {
	for i, r := range p.Rules {
		if (r.Category == "" || r.Category == category) && (r.Where == "" || Where(r.Where) == w) {
			return r.Actions, false, "rules[" + strconv.Itoa(i) + "]"
		}
	}
	if p.Default == nil {
		return nil, true, ""
	}
	return p.Default, false, "default"
}

// apply: the decision as the policy lets it stand. Only a decision that changes something (a revert, a kept fix) is
// checked; one without an action (report-only, keep without a fix, suggest) is returned as it is.
func (p *AllowPolicy) apply(in Input, dec Decision) Decision {
	var action string
	switch {
	case dec.Kind == Revert:
		action = ActionRevert
	case dec.Kind == Keep && in.Fix != nil && !For(in.Category).Manual && in.Axes.Where != NotAFault:
		action = ActionFix
	default:
		return dec
	}
	report := func(why string) Decision {
		return Decision{Kind: ReportOnly, Suggest: dec.Suggest, Policy: why}
	}
	if p.MinConfidence > 0 && in.Confidence != nil && *in.Confidence < p.MinConfidence {
		return report(fmt.Sprintf("confidence %.2f below action_policy.allow.min_confidence %.2f", *in.Confidence, p.MinConfidence))
	}
	if p.NeedsHuman && in.Fix != nil && len(in.Fix.NeedsHuman) > 0 {
		return report("the fix has fields a human must fill (" + strings.Join(in.Fix.NeedsHuman, ", ") + ")")
	}
	acts, all, rule := p.allowed(in.Category, in.Axes.Where)
	if all {
		return dec
	}
	for _, a := range acts {
		if a == action {
			return dec
		}
	}
	return report(fmt.Sprintf("action %s is not allowed for category %s / where %s (action_policy.allow.%s)", action, in.Category, in.Axes.Where, rule))
}
