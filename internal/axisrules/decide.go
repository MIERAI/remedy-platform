// Package axisrules: the axis rules of a conclusion — moved out of the kernel's decision package (architecture v2,
// slim kernel) because they are domain rules, not safety: the platform's facts read from the context labels (Facts,
// the repository commit, drift, upstream), the origin resolution (ResolveFull), fix surfaces and the drift table,
// the 2026-12-14 fix parts (Fixes), the 1.1 category names (legacy.go), the drift resync a category
// gets from the facts (PlatformFix), and Decide: revert / keep / suggest / report-only from the axes and the facts.
// The vocabulary (decide.Where, decide.Origin, decide.Vocab), the action policy tiers, the category policies and the
// allow-list stay in package decide: Decide ends with decide.AllowPolicy.Apply, and the loop applies
// decide.AllowPolicy.Final to every finished diagnosis.
package axisrules

import (
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

// TemplateMode: what becomes of a fix whose values the model filled in (a fix template other than restore-probe).
type TemplateMode string

const (
	TemplatePR      TemplateMode = "pr"      // it is proposed as the fix (default)
	TemplateSuggest TemplateMode = "suggest" // it is only written into the report as a suggestion
)

// ValidTemplateMode: "" (= pr) or one of the modes.
func ValidTemplateMode(m string) bool {
	return m == "" || m == string(TemplatePR) || m == string(TemplateSuggest)
}

// Input: one conclusion as Decide sees it.
type Input struct {
	Category string
	Axes     decide.Axes
	// Fix: the fix chosen so far (model template, platform fix) or nil; Template: its values came from the model.
	Fix      *contract.FixSpec
	Template bool
	Mode     TemplateMode
	// Facts: the platform's facts about the repository commit (its fields, whether it is a single-workload change).
	Facts Facts
	// Tier: the action policy tier ("" = default). The lab tier's difference table (TierDiff) changes nothing Decide
	// reads yet: Decide is the same in both tiers.
	Tier decide.Tier
	// Allow: the operator's allow-list (action_policy.allow); nil = off, Decide as before. Confidence: the
	// conclusion's confidence (AI; nil = none, e.g. a rule), read only by Allow. Fix.NeedsHuman is read only by Allow.
	Allow      *decide.AllowPolicy
	Confidence *float64
}

// configWheres: where a revert is the usual fix when the platform does not know which fields the commit changed (older
// data, a commit that could not be compared). With the commit's fields, revertable decides instead. (Image and
// Observability are in revertable's fallback with their own conditions, not here: Expected reads this map too.)
var configWheres = map[decide.Where]bool{decide.StartupConfig: true, decide.RuntimeConfig: true, decide.Resources: true, decide.Probe: true, decide.Scheduling: true}

// humanWheres: causes a human fixes (outside what the platform's plugins change); reported, never "no fix". Policy
// (ACTION-POLICY 3): database objects, credentials, network policies, nodes and cluster-level objects are not changed
// automatically until a plugin has an object-level revert. Admission (an admission webhook / policy, a cluster-level
// object; vocabulary v0.2 only — without it no conclusion has that place) and NodeComponent (a node / control-plane
// component; vocabulary v0.3 only) are reported the same way. With action_policy.revert_network_fields one network case
// is not: a commit that changed only the workload's own pod template network fields (Facts.networkRevert).
var humanWheres = map[decide.Where]bool{decide.Dependency: true, decide.Network: true, decide.DBInternal: true, decide.StrayObject: true, decide.LoadImbalance: true, decide.Credentials: true, decide.Admission: true, decide.NodeComponent: true}

// revertable: whether undoing the repository commit (revert-change) is the fix for a fault of place w that came in
// through it. It is decided by what the commit is, not by listing places: a single-workload commit (nothing but the
// workload and the ConfigMaps it references) whose changed fields are in the fix surface of w. A place without a field
// surface never; image / code faults whose commit changed the image are the rollback mitigation's. Without the
// commit's fields: the configWheres fallback, and two places with a condition of their own: observability (a revert
// cannot make a monitoring fault worse; the plugin refuses what it cannot undo cleanly) and image when the repository
// commit is known (RepoYes) and the target's recent change is not an image change (nothing to roll back to).
func revertable(w decide.Where, f Facts) bool {
	surface, ok := f.surface(w)
	if !ok {
		return false
	}
	if len(f.CommitPaths) == 0 {
		return configWheres[w] || w == decide.Observability || (w == decide.Image && f.Repo == RepoYes && !f.ImageChanged)
	}
	if len(f.CommitOthers) > 0 {
		return false
	}
	if w == decide.Image || w == decide.Code {
		for _, p := range f.CommitPaths {
			if pathFits(p, []string{"image"}) {
				return false // an image change is the rollback mitigation's
			}
		}
	}
	for _, p := range f.CommitPaths {
		if pathFits(p, surface) {
			return true
		}
	}
	return false
}

// Decide applies the axis rules in order:
//  1. manual categories and not_a_fault keep their action (a human action / L0 no fix);
//  2. a cause a human must fix (dependency, network, database internals, a stray object, load imbalance) → report-only;
//     with action_policy.revert_network_fields a network fault goes on to 3 when its commit changed only the workload's
//     own pod template network fields (Facts.networkRevert), and is report-only unless that gives the revert;
//  3. a configuration fault that came in through the repository → revert that change (from the repository's history),
//     unless a model-filled template fix is proposed (pr mode): that direct fix stands, the revert is the platform's
//     own fix for when there is none (the plugin refuses a revert it cannot do cleanly, so a working template fix is
//     not traded for a refusal);
//     With action_policy.revert_only_cause a commit whose revert would undo more than the cause, or that only set up
//     the condition (Facts.revertBeyondCause), is reported instead: report-only, the template fix included;
//  4. a model-filled template fix in suggest mode → suggestion only;
//  5. otherwise the category's action stands.
//
// With an allow-list (Input.Allow) the result then goes through it: a revert or a kept fix it does not allow is
// report-only (decide.AllowPolicy.Apply).
func Decide(in Input) decide.Decision {
	dec := decideAxes(in)
	if in.Allow != nil {
		dec = in.Allow.Apply(in.Category, in.Axes.Where, in.Fix, in.Confidence, dec)
	}
	return dec
}

// decideAxes: the axis rules (Decide without the allow-list).
func decideAxes(in Input) decide.Decision {
	if decide.For(in.Category).Manual || in.Axes.Where == decide.NotAFault {
		return decide.Decision{Kind: decide.Keep}
	}
	// netRevert: action_policy.revert_network_fields — a network fault whose commit changed only the workload's own pod
	// template network fields goes on to the revert below; anything but that revert stays report-only.
	netRevert := in.Axes.Where == decide.Network && in.Facts.networkRevert(in.Axes.Origin)
	if humanWheres[in.Axes.Where] && !netRevert {
		return decide.Decision{Kind: decide.ReportOnly}
	}
	tpl := in.Template && in.Fix != nil
	suggest := tpl && in.Mode == TemplateSuggest
	if in.Axes.Origin == decide.GitopsChange && revertable(in.Axes.Where, in.Facts) && !in.Facts.upstreamOnly() && in.Facts.revertBeyondCause(in.Axes.Where) {
		return decide.Decision{Kind: decide.ReportOnly, BeyondCause: true} // action_policy.revert_only_cause: the commit is not just the cause
	}
	if in.Axes.Origin == decide.GitopsChange && revertable(in.Axes.Where, in.Facts) && (!tpl || suggest) && !in.Facts.upstreamOnly() {
		return decide.Decision{Kind: decide.Revert, Fix: &contract.FixSpec{Plugin: "gitops", Op: decide.OpRevertChange, Fields: map[string]any{}}, Suggest: suggest}
	}
	if suggest {
		return decide.Decision{Kind: decide.Suggest, Suggest: true}
	}
	if netRevert {
		return decide.Decision{Kind: decide.ReportOnly} // a network fault: the revert or nothing (never the category's fix)
	}
	return decide.Decision{Kind: decide.Keep}
}

// Expected: the action Decide leads to for a pair of axes when the platform's facts allow it (for scoring labeled
// scenarios): no-fix, report-only, pr (a fix PR: revert, resync, template), rollback (an image rollback mitigation).
// templatePR: whether model-filled template fixes are proposed (TemplatePR) — with suggest they are report-only.
// t: the action policy tier; the lab tier's difference table changes nothing Expected reads yet (an out-of-band
// configuration fault already expects pr: the resync).
func Expected(t decide.Tier, a decide.Axes, templatePR bool) string {
	return ExpectedIn(Fixes{}, t, a, templatePR)
}

// ExpectedIn: Expected under the switches x (Fixes{} = Expected). With RevertNetworkFields a network fault from the
// repository expects pr (revert-change), when the commit changed only the workload's own pod template network fields.
func ExpectedIn(x Fixes, t decide.Tier, a decide.Axes, templatePR bool) string {
	switch {
	case a.Where == decide.NotAFault:
		return "no-fix"
	case x.RevertNetworkFields && a.Where == decide.Network && a.Origin == decide.GitopsChange:
		return "pr" // revert-change: hostAliases / dnsConfig / ports changed in the repository
	case a.Where == decide.Observability && a.Origin == decide.GitopsChange:
		return "pr" // revert-change: a port renamed in the repository
	case humanWheres[a.Where], a.Where == decide.Observability:
		return "report-only"
	case a.Where == decide.Spec:
		return "pr" // api-factory design book
	case a.Origin == decide.OutOfBand && (configWheres[a.Where] || a.Where == decide.Image || a.Where == decide.Code):
		return "pr" // resync to the declared state
	case a.Origin == decide.GitopsChange && (a.Where == decide.Image || a.Where == decide.Code):
		return "rollback"
	case a.Origin == decide.GitopsChange && configWheres[a.Where]:
		return "pr" // revert-change
	case a.Where == decide.Capacity:
		return "pr" // replicas / scale-out
	case (a.Where == decide.Resources || a.Where == decide.Probe) && templatePR:
		return "pr" // model-filled template
	}
	return "report-only"
}
