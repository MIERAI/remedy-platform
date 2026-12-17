package propose

import (
	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/fixer/live"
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
	return DefaultVerifyFallback(p, s, defaults, discriminating, nil)
}

// DefaultVerifyFallback: DefaultVerifyOpts; with fallback (verify.fallback, nil = off) a proposal for which no default
// is found gets the generic check: the alert that triggered it stops firing (verify.TriggerQuery == 0, firing at
// detection, so it tells a working fix from none), with the fallback's source, within and hold. The rest of resolved
// comes from the verifier as for any root fix: the workload is healthy (verify.workload_health, required by the
// configuration check), no new alert in the namespace (regression watch), and the cause checks the fix has of its own
// (revert_cause for a revert-change, the drift check for a resync). Only for an alert-born symptom of a Kubernetes
// workload (the health check needs one: healthChecked); otherwise no verify, as before.
func DefaultVerifyFallback(p *contract.Proposal, s contract.Symptom, defaults map[string]contract.VerifySpec, discriminating bool, fallback *contract.VerifySpec) error {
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
		if tq := verify.TriggerQuery(s); fallback != nil && tq != "" && healthChecked(s.Target) {
			p.Verify = verifySpec(p.Category, p.Change, &contract.VerifySpec{Source: fallback.Source, Query: tq, Expect: "== 0",
				Within: fallback.Within, Hold: fallback.Hold})
		}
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

// healthChecked: the workload health check (verifycheck.Health) looks at this target — a Kubernetes workload, also when
// it serves factory APIs.
func healthChecked(t contract.Target) bool {
	return t.Namespace != "" && t.Name != "" && (t.Kind == "k8s-workload" || t.Kind == "factory-api")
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
	direct := prop.Change.Plugin == live.Plugin // a live op (§6.40): whatever the layer, verified like any fix
	if CodeLevel(*prop) && !direct {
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
	fallback := p.FallbackVerify
	if direct && fallback == nil {
		fallback = p.LiveVerify
	}
	if err := DefaultVerifyFallback(prop, s, p.VerifyDefaults, p.DiscriminatingVerify, fallback); err != nil {
		return false, true, i18n.T("scope.verify-expand", prop.Category, err, NoVerifyNote())
	}
	if prop.Verify == nil {
		return false, true, i18n.T("scope.no-verify-cat", NoVerifyNote(), prop.Category)
	}
	if direct {
		LiveCause(prop, nil)
	}
	return true, true, ""
}

// LiveCause: the cause check of a live op (§6.40) — the one the change names (fields check_source / check_query /
// check_expect), or c (a free session's, named when it ended) — as the proposal's verify.cause. A verify that already has
// a cause keeps it; a check without source, query or expect is ignored.
func LiveCause(prop *contract.Proposal, c *contract.VerifyCheck) {
	if prop.Verify == nil || prop.Verify.Cause != nil {
		return
	}
	if c == nil {
		f := prop.Change.Fields
		src, _ := f[live.FieldCheckSource].(string)
		q, _ := f[live.FieldCheckQuery].(string)
		e, _ := f[live.FieldCheckExpect].(string)
		c = &contract.VerifyCheck{Source: src, Query: q, Expect: e}
	}
	if c.Source == "" || c.Query == "" || c.Expect == "" {
		return
	}
	v := *prop.Verify
	cc := *c
	v.Cause = &cc
	prop.Verify = &v
}
