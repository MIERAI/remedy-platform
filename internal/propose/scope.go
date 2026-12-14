package propose

import (
	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

// PR scope (NEXT.md 15): a PR is opened only where the platform can both land the fix and confirm it
// afterwards. Code-level conclusions (L3 / L4, or an issue as the fix) never become PRs, and neither
// does a proposal without a verify spec: after the merge nobody could tell whether it worked, and the
// incident would sit in `merged` forever.

// NoVerifyNote: the report-only reason of a proposal without a verify spec.
func NoVerifyNote() string { return i18n.T("scope.no-verify") }

// CodeLevel: the proposal is a code-level problem (L3 / L4, or its fix is an issue for a human).
func CodeLevel(p contract.Proposal) bool {
	return p.Layer == contract.L3Code || p.Layer == contract.L4Factory || p.Change.Plugin == "issue"
}

// DefaultVerify fills in the per-category default verify spec (user config verify.defaults) when the
// diagnosis brought none — AI diagnoses never do, and the platform does not invent queries. The
// template is expanded for the symptom like a rule's verify ($api, $namespace, $name, $label_x, ...);
// the memory_leak mitigation default applies on top. A diagnosis's own verify always wins. A category without a
// default of its own takes its 1.1 counterpart's, then its where's (axisrules.VerifyCategories).
func DefaultVerify(p *contract.Proposal, s contract.Symptom, defaults map[string]contract.VerifySpec) error {
	return DefaultVerifyOpts(p, s, defaults, false)
}

// DefaultVerifyOpts: DefaultVerify; with discriminating (verify.discriminating) a proposal of a configuration value
// (where runtime_config) whose default would be borrowed from another category — the 1.1 counterpart / the where's
// category, crash_loop_bad_config: restarts == 0, already true for a fault that never restarted anything — is checked
// by the recovery of the alert that triggered it instead (verify.TriggerQuery == 0: firing at detection, so it tells a
// working fix from none), with the borrowed default's source, within and hold. A default configured for the category
// itself still wins; a symptom that is not alert-born keeps the borrowed default.
func DefaultVerifyOpts(p *contract.Proposal, s contract.Symptom, defaults map[string]contract.VerifySpec, discriminating bool) error {
	if p.Verify != nil {
		return nil
	}
	var tmpl contract.VerifySpec
	ok, borrowed := false, false
	for i, c := range axisrules.VerifyCategories(p.Category, p.Where) { // a new category name / its where fall back to 1.1 defaults
		if tmpl, ok = defaults[c]; ok {
			borrowed = i > 0
			break
		}
	}
	if !ok {
		return nil
	}
	if discriminating && borrowed && configValue(p) {
		if tq := verify.TriggerQuery(s); tq != "" {
			p.Verify = &contract.VerifySpec{Source: tmpl.Source, Query: tq, Expect: "== 0", Within: tmpl.Within, Hold: tmpl.Hold}
			return nil
		}
	}
	v, err := rule.NewVars(s).RenderVerify(tmpl)
	if err != nil {
		return err
	}
	p.Verify = verifySpec(p.Category, p.Change, &v)
	return nil
}

// configValue: a proposal of a configuration value the process reads while it runs (where runtime_config, or a category
// that implies it).
func configValue(p *contract.Proposal) bool {
	if p.Where != "" {
		return decide.Where(p.Where) == decide.RuntimeConfig
	}
	a, _ := axisrules.AxesOf(p.Category)
	return a.Where == decide.RuntimeConfig
}

// scope: whether the proposal may become a PR, and (when not) whether to keep it on the incident as
// the description of what would have been proposed, plus the Chinese reason.
func (p *Proposer) scope(prop *contract.Proposal, s contract.Symptom) (ok, keep bool, why string) {
	if CodeLevel(*prop) {
		why = i18n.T("scope.code", prop.Layer, prop.Category)
		if p.NoIssues {
			return false, false, why + "(propose.issues: false)"
		}
		if prop.Change.Plugin == "issue" {
			if t, _ := prop.Change.Fields["title"].(string); t != "" {
				why += i18n.T("scope.issue", t)
			}
		}
		return false, true, why
	}
	if err := DefaultVerifyOpts(prop, s, p.VerifyDefaults, p.DiscriminatingVerify); err != nil {
		return false, true, i18n.T("scope.verify-expand", prop.Category, err, NoVerifyNote())
	}
	if prop.Verify == nil {
		return false, true, i18n.T("scope.no-verify-cat", NoVerifyNote(), prop.Category)
	}
	return true, true, ""
}
