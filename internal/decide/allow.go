package decide

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Actions an allow-list (AllowPolicy) names.
const (
	// ActionRevert: the platform's revert of the repository commit (Decide's Revert).
	ActionRevert = "revert"
	// ActionFix: a fix the conclusion brings (a category's fix, a model-filled template, a platform fix) that Decide
	// keeps.
	ActionFix = "fix"
	// ActionAll: every action and every op (allow-list v3: "all where × all ops"); in mitigations, every mitigation op.
	// Only a synthetic-data instance may configure it (the configuration check refuses it otherwise).
	ActionAll = "*"
)

// An action can also be one change op, written <plugin>/<op> (the ops of the fixer plugins: gitops/resync,
// gitops/set-resources, gitops/revert-change, api-factory/add-rule, …): it allows that op only. gitops/revert-change is
// the op of the revert (the same as revert); any other op names a kept fix. "fix" stays every kept fix.

// opAction: an action of the form <plugin>/<op>.
func opAction(a string) bool {
	plugin, op, ok := strings.Cut(a, "/")
	return ok && name(plugin) && name(op)
}

// name: a plugin or op name (lower case letters, digits, '-').
func name(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		lower, digit := r >= 'a' && r <= 'z', r >= '0' && r <= '9'
		if !lower && !digit && r != '-' {
			return false
		}
	}
	return true
}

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
	// Mitigations: the mitigation ops (<plugin>/<op>, e.g. gitops/rollback) that may become a PR; nil = mitigations are
	// not checked (as before), [] = none. Read only by Final.
	Mitigations []string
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
			if a != ActionRevert && a != ActionFix && a != ActionAll && !opAction(a) {
				return fmt.Errorf("action_policy.allow%s: unknown action %q (%s | %s | <plugin>/<op>)", where, a, ActionRevert, ActionFix)
			}
		}
		return nil
	}
	for _, m := range p.Mitigations {
		if m != ActionAll && !opAction(m) {
			return fmt.Errorf("action_policy.allow.mitigations: %q is not <plugin>/<op>", m)
		}
	}
	for i, r := range p.Rules {
		// a where of the newest vocabulary: the same allow-list works with the vocabulary switch on or off (a rule for
		// a place the vocabulary in use does not have never matches)
		if r.Where != "" && !VocabV03.ValidWhere(r.Where) {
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

// Apply: the decision as the policy lets it stand, for a conclusion of category / where with the fix chosen so far
// (fix; nil = none) and its confidence (nil = none, e.g. a rule). Only a decision that changes something (a revert, a
// kept fix) is checked; one without an action (report-only, keep without a fix, suggest) is returned as it is. The
// axis rules (package axisrules) call it last; the loop applies Final to every finished diagnosis as well.
func (p *AllowPolicy) Apply(category string, where Where, fix *contract.FixSpec, confidence *float64, dec Decision) Decision {
	var action string
	var change *contract.FixSpec
	switch {
	case dec.Kind == Revert:
		action, change = ActionRevert, dec.Fix
	case dec.Kind == Keep && fix != nil && !For(category).Manual && where != NotAFault:
		action, change = ActionFix, fix
	default:
		return dec
	}
	if why := p.deny(category, where, confidence, action, change); why != "" {
		return Decision{Kind: ReportOnly, Suggest: dec.Suggest, Policy: why}
	}
	return dec
}

// deny: why the policy does not allow the action (revert / fix) with the change fix for a conclusion; "" = allowed.
func (p *AllowPolicy) deny(category string, w Where, confidence *float64, action string, fix *contract.FixSpec) string {
	if p.MinConfidence > 0 && confidence != nil && *confidence < p.MinConfidence {
		return fmt.Sprintf("confidence %.2f below action_policy.allow.min_confidence %.2f", *confidence, p.MinConfidence)
	}
	if p.NeedsHuman && fix != nil && len(fix.NeedsHuman) > 0 {
		return "the fix has fields a human must fill (" + strings.Join(fix.NeedsHuman, ", ") + ")"
	}
	acts, all, rule := p.allowed(category, w)
	if all {
		return ""
	}
	op := ""
	if fix != nil {
		op = fix.Plugin + "/" + fix.Op
	}
	for _, a := range acts {
		if a == ActionAll || a == action || (op != "" && a == op) {
			return ""
		}
	}
	what := action
	if op != "" {
		what += " (" + op + ")"
	}
	return fmt.Sprintf("action %s is not allowed for category %s / where %s (action_policy.allow.%s)", what, category, w, rule)
}

// Final: the allow-list over a finished diagnosis, after everything that may still have set its change (a rule's own
// fix, the drift reconciliation's resync, a mitigation): a fix it does not allow is dropped and the diagnosis is
// report-only (fixWhy says why); a mitigation is made report-only (still shown in reports; mitWhy says why) when
// Mitigations is set and does not list its op. English, for the caller's reason text; "" = unchanged. A diagnosis
// Decide already passed passes again unchanged.
func (p *AllowPolicy) Final(d *contract.Diagnosis) (fixWhy, mitWhy string) {
	if p == nil || d == nil || d.Conclusion == nil {
		return "", ""
	}
	c := d.Conclusion
	if f := d.Fix; f != nil && !d.ReportOnly && !For(c.Category).Manual && c.Where != string(NotAFault) {
		action := ActionFix
		if f.Plugin == "gitops" && f.Op == OpRevertChange {
			action = ActionRevert
		}
		var conf *float64
		if d.By == "ai" {
			v := c.Confidence
			conf = &v
		}
		if fixWhy = p.deny(c.Category, Where(c.Where), conf, action, f); fixWhy != "" {
			d.Fix, d.Target, d.ReportOnly = nil, nil, true
		}
	}
	if m := d.Mitigation; m != nil && !m.ReportOnly && p.Mitigations != nil {
		op := m.Fix.Plugin + "/" + m.Fix.Op
		ok := false
		for _, a := range p.Mitigations {
			ok = ok || a == op || a == ActionAll
		}
		if !ok {
			mitWhy = "mitigation " + op + " is not in action_policy.allow.mitigations"
			mm := *m
			mm.ReportOnly, mm.Reason = true, mitWhy
			d.Mitigation = &mm
		}
	}
	return fixWhy, mitWhy
}
