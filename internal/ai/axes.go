package ai

import (
	"fmt"
	"log/slog"
	"sort"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// applyAxes: the conclusion's two axes (the model's where / origin, checked against the category and the
// platform's facts) and the action decide derives from them. It runs after the category's own fix / mitigation
// were chosen and only narrows or replaces them: a cause a human fixes is reported, a configuration change that
// came in through the repository is reverted from the repository's history (unless a model-filled template fix is
// proposed), a model-filled template fix becomes a suggestion in suggest mode.
func (d *Diagnoser) applyAxes(diag *contract.Diagnosis, s contract.Symptom) {
	c := diag.Conclusion
	if c == nil {
		return
	}
	if d.Fixes.RevertUpstream && d.revertUpstream(diag, s) {
		return
	}
	facts := axisrules.FactsOfTarget(s.Target.Name, s.Target.Labels).WithFixes(d.Fixes)
	res := axisrules.ResolveFullIn(d.Vocab, c.Category, c.Where, c.Origin, facts)
	a := res.Axes
	cc := *c
	cc.Where, cc.Origin = string(a.Where), string(a.Origin)
	cc.OriginModel, cc.OriginSource = c.Origin, res.Source
	diag.Conclusion = &cc
	switch {
	case res.Note == "":
	case res.Source == axisrules.SourceRepo:
		diag.Reason = joinReason(diag.Reason, i18n.T("ai.origin-from-repo", c.Origin))
	case res.Source == axisrules.SourceDrift:
		diag.Reason = joinReason(diag.Reason, i18n.T("ai.origin-from-drift", c.Origin))
	case res.Unverified:
		diag.Reason = joinReason(diag.Reason, i18n.T("ai.origin-unverified", c.Origin))
	case res.Source != axisrules.SourceFacts:
		// kept (the model's or the category's) with a note: the only such case is gitops_change resting on an upstream
		// workload's commit and rollout (ResolveFullIn), which the facts support — not "unsupported, taken as unknown"
		diag.Reason = joinReason(diag.Reason, i18n.T("ai.origin-upstream-kept", string(a.Origin)))
	default:
		diag.Reason = joinReason(diag.Reason, i18n.T("ai.origin-unsupported", c.Origin))
	}
	tpl := diag.Fix != nil && diag.Fix.Plugin == "gitops" && templateOp(diag.Fix.Op) && diag.Fix.Op != "restore-probe"
	in := axisrules.Input{Category: cc.Category, Axes: a, Fix: diag.Fix, Template: tpl, Mode: d.TemplateFixes, Facts: facts, Tier: d.PolicyTier}
	if d.Allow != nil {
		conf := c.Confidence
		in.Allow, in.Confidence = d.Allow, &conf
	}
	dec := axisrules.Decide(in)
	if dec.Suggest && diag.Fix != nil {
		diag.Reason = joinReason(diag.Reason, i18n.T("ai.template-suggest", fixText(*diag.Fix)))
	}
	switch dec.Kind {
	case decide.ReportOnly:
		diag.Fix, diag.Target = nil, nil
		diag.ReportOnly = true
		if dec.Policy != "" {
			diag.Reason = joinReason(diag.Reason, i18n.T("ai.allow-report", dec.Policy))
		} else if a.Origin == decide.GitopsChange && facts.OnlyCondition(a.Where) {
			diag.Reason = joinReason(diag.Reason, i18n.T("ai.revert-only-condition", cc.Where))
		} else if dec.BeyondCause {
			diag.Reason = joinReason(diag.Reason, i18n.T("ai.revert-beyond-cause", cc.Where))
		} else {
			diag.Reason = joinReason(diag.Reason, i18n.T("ai.axis-report", cc.Where))
		}
	case decide.Revert:
		diag.Fix, diag.Target = dec.Fix, nil
		if cc.Layer == contract.L0NoFix {
			cc.Layer = contract.L1Config
		}
		diag.Reason = joinReason(diag.Reason, i18n.T("ai.axis-revert", cc.Where))
	case decide.Suggest:
		diag.Fix = nil
	}
}

// revertUpstream (action_policy.revert_upstream): the model names as culprit another workload of the target's namespace
// and the platform's facts show that workload's own repository commit and rollout (axisrules.FactsOfUpstream): the
// origin is resolved and Decide runs over that workload's facts, and a revert becomes the revert of its commit (fields
// kind / name; the proposal targets it). Applied only when that ends in a revert from the repository's facts; false =
// nothing was changed and the axes are applied on the target's own facts, as without the switch.
func (d *Diagnoser) revertUpstream(diag *contract.Diagnosis, s contract.Symptom) bool {
	c := diag.Conclusion
	facts, kind, name, ok := axisrules.FactsOfUpstream(s.Target, c.CulpritObject)
	if !ok {
		return false
	}
	facts = facts.WithFixes(d.Fixes)
	res := axisrules.ResolveFullIn(d.Vocab, c.Category, c.Where, c.Origin, facts)
	if res.Origin != decide.GitopsChange || res.Source != axisrules.SourceRepo {
		return false
	}
	tpl := diag.Fix != nil && diag.Fix.Plugin == "gitops" && templateOp(diag.Fix.Op) && diag.Fix.Op != "restore-probe"
	in := axisrules.Input{Category: c.Category, Axes: res.Axes, Fix: diag.Fix, Template: tpl, Mode: d.TemplateFixes, Facts: facts, Tier: d.PolicyTier}
	if d.Allow != nil {
		conf := c.Confidence
		in.Allow, in.Confidence = d.Allow, &conf
	}
	dec, ok := axisrules.DecideUpstream(in, kind, name)
	if !ok {
		return false
	}
	cc := *c
	cc.Where, cc.Origin = string(res.Where), string(res.Origin)
	cc.OriginModel, cc.OriginSource = c.Origin, res.Source
	if cc.Layer == contract.L0NoFix {
		cc.Layer = contract.L1Config
	}
	diag.Conclusion = &cc
	if dec.Suggest && diag.Fix != nil {
		diag.Reason = joinReason(diag.Reason, i18n.T("ai.template-suggest", fixText(*diag.Fix)))
	}
	diag.Fix = dec.Fix
	diag.Target = &contract.Target{Kind: "k8s-workload", Name: name, Namespace: s.Target.Namespace, Repo: s.Target.Repo}
	diag.Reason = joinReason(diag.Reason, i18n.T("ai.upstream-revert", kind, name, s.Target.Name))
	return true
}

// fixText: a fix as one line for a report (op and its values).
func fixText(f contract.FixSpec) string {
	s := f.Op
	if f.Value != nil {
		s += " " + truncate(fmt.Sprint(f.Value), 60)
	}
	keys := make([]string, 0, len(f.Fields))
	for k := range f.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s += " " + k + "=" + truncate(fmt.Sprint(f.Fields[k]), 60)
	}
	return s
}

// labDecision: a platform fix that only the lab tier's difference table allows (a resync of a drift that includes env
// values changed live) is logged at WARN, every time. Names only: the object, never a value.
func labDecision(t decide.Tier, f *contract.FixSpec, s contract.Symptom) {
	if f == nil || f.Op != "resync" || !t.Diff().EnvValueDrift || !axisrules.EnvDrift(s.Target.Labels) {
		return
	}
	slog.Warn("LAB ONLY: action_policy.tier lab: resync of a drift that includes env values changed live",
		"tier", t.Name(), "symptom", s.ID, "kind", f.Fields["kind"], "name", f.Fields["name"])
}
