package decide

import "github.com/MIERAI/remedy-platform/internal/contract"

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

// Kind: the outcome of Decide.
type Kind string

const (
	Keep       Kind = "keep"        // the category's action stands (template fix, platform fix, mitigation, L0 no-fix)
	ReportOnly Kind = "report-only" // a human acts: no fix; the report says what was found
	Revert     Kind = "revert"      // undo the repository change that introduced the fault (gitops revert-change)
	Suggest    Kind = "suggest"     // the model-filled fix goes into the report, not into a PR
)

// OpRevertChange: the gitops op that undoes the newest repository change of the target workload (the plugin finds
// the commit in the repository's history and refuses when it is not a clean, single-workload change).
const OpRevertChange = "revert-change"

// Input: one conclusion as Decide sees it.
type Input struct {
	Category string
	Axes     Axes
	// Fix: the fix chosen so far (model template, platform fix) or nil; Template: its values came from the model.
	Fix      *contract.FixSpec
	Template bool
	Mode     TemplateMode
	// Facts: the platform's facts about the repository commit (its fields, whether it is a single-workload change).
	Facts Facts
	// Tier: the action policy tier ("" = default). The lab tier's difference table (TierDiff) changes nothing Decide
	// reads yet: Decide is the same in both tiers.
	Tier Tier
	// Allow: the operator's allow-list (action_policy.allow); nil = off, Decide as before. Confidence: the
	// conclusion's confidence (AI; nil = none, e.g. a rule), read only by Allow. Fix.NeedsHuman is read only by Allow.
	Allow      *AllowPolicy
	Confidence *float64
}

// Decision: what the platform does.
type Decision struct {
	Kind Kind
	Fix  *contract.FixSpec // Revert: the platform-built fix
	// Suggest: the model-filled fix that was there goes into the report as a suggestion (Kind Suggest, or a Revert
	// that replaced it in suggest mode).
	Suggest bool
	// Policy: why the allow-list (Input.Allow) made the decision report-only ("" = it did not; English, for logs and
	// reasons).
	Policy string
}

// configWheres: where a revert is the usual fix when the platform does not know which fields the commit changed (older
// data, a commit that could not be compared). With the commit's fields, revertable decides instead. (Image and
// Observability are in revertable's fallback with their own conditions, not here: Expected reads this map too.)
var configWheres = map[Where]bool{StartupConfig: true, RuntimeConfig: true, Resources: true, Probe: true, Scheduling: true}

// humanWheres: causes a human fixes (outside what the platform's plugins change); reported, never "no fix". Policy
// (ACTION-POLICY 3): database objects, credentials, network policies, nodes and cluster-level objects are not changed
// automatically until a plugin has an object-level revert. Admission (an admission webhook / policy, a cluster-level
// object; vocabulary v0.2 only — without it no conclusion has that place) and NodeComponent (a node / control-plane
// component; vocabulary v0.3 only) are reported the same way.
var humanWheres = map[Where]bool{Dependency: true, Network: true, DBInternal: true, StrayObject: true, LoadImbalance: true, Credentials: true, Admission: true, NodeComponent: true}

// revertable: whether undoing the repository commit (revert-change) is the fix for a fault of place w that came in
// through it. It is decided by what the commit is, not by listing places: a single-workload commit (nothing but the
// workload and the ConfigMaps it references) whose changed fields are in the fix surface of w. A place without a field
// surface never; image / code faults whose commit changed the image are the rollback mitigation's. Without the
// commit's fields: the configWheres fallback, and two places with a condition of their own: observability (a revert
// cannot make a monitoring fault worse; the plugin refuses what it cannot undo cleanly) and image when the repository
// commit is known (RepoYes) and the target's recent change is not an image change (nothing to roll back to).
func revertable(w Where, f Facts) bool {
	if _, ok := fixSurface[w]; !ok {
		return false
	}
	if len(f.CommitPaths) == 0 {
		return configWheres[w] || w == Observability || (w == Image && f.Repo == RepoYes && !f.ImageChanged)
	}
	if len(f.CommitOthers) > 0 {
		return false
	}
	if w == Image || w == Code {
		for _, p := range f.CommitPaths {
			if pathFits(p, []string{"image"}) {
				return false // an image change is the rollback mitigation's
			}
		}
	}
	for _, p := range f.CommitPaths {
		if pathFits(p, fixSurface[w]) {
			return true
		}
	}
	return false
}

// Decide applies the axis rules in order:
//  1. manual categories and not_a_fault keep their action (a human action / L0 no fix);
//  2. a cause a human must fix (dependency, network, database internals, a stray object, load imbalance) → report-only;
//  3. a configuration fault that came in through the repository → revert that change (from the repository's history),
//     unless a model-filled template fix is proposed (pr mode): that direct fix stands, the revert is the platform's
//     own fix for when there is none (the plugin refuses a revert it cannot do cleanly, so a working template fix is
//     not traded for a refusal);
//  4. a model-filled template fix in suggest mode → suggestion only;
//  5. otherwise the category's action stands.
//
// With an allow-list (Input.Allow) the result then goes through it: a revert or a kept fix it does not allow is
// report-only (AllowPolicy.apply).
func Decide(in Input) Decision {
	dec := decideAxes(in)
	if in.Allow != nil {
		dec = in.Allow.apply(in, dec)
	}
	return dec
}

// decideAxes: the axis rules (Decide without the allow-list).
func decideAxes(in Input) Decision {
	if For(in.Category).Manual || in.Axes.Where == NotAFault {
		return Decision{Kind: Keep}
	}
	if humanWheres[in.Axes.Where] {
		return Decision{Kind: ReportOnly}
	}
	tpl := in.Template && in.Fix != nil
	suggest := tpl && in.Mode == TemplateSuggest
	if in.Axes.Origin == GitopsChange && revertable(in.Axes.Where, in.Facts) && (!tpl || suggest) && !in.Facts.upstreamOnly() {
		return Decision{Kind: Revert, Fix: &contract.FixSpec{Plugin: "gitops", Op: OpRevertChange, Fields: map[string]any{}}, Suggest: suggest}
	}
	if suggest {
		return Decision{Kind: Suggest, Suggest: true}
	}
	return Decision{Kind: Keep}
}

// Expected: the action Decide leads to for a pair of axes when the platform's facts allow it (for scoring labeled
// scenarios): no-fix, report-only, pr (a fix PR: revert, resync, template), rollback (an image rollback mitigation).
// templatePR: whether model-filled template fixes are proposed (TemplatePR) — with suggest they are report-only.
// t: the action policy tier; the lab tier's difference table changes nothing Expected reads yet (an out-of-band
// configuration fault already expects pr: the resync).
func Expected(t Tier, a Axes, templatePR bool) string {
	switch {
	case a.Where == NotAFault:
		return "no-fix"
	case a.Where == Observability && a.Origin == GitopsChange:
		return "pr" // revert-change: a port renamed in the repository
	case humanWheres[a.Where], a.Where == Observability:
		return "report-only"
	case a.Where == Spec:
		return "pr" // api-factory design book
	case a.Origin == OutOfBand && (configWheres[a.Where] || a.Where == Image || a.Where == Code):
		return "pr" // resync to the declared state
	case a.Origin == GitopsChange && (a.Where == Image || a.Where == Code):
		return "rollback"
	case a.Origin == GitopsChange && configWheres[a.Where]:
		return "pr" // revert-change
	case a.Where == Capacity:
		return "pr" // replicas / scale-out
	case (a.Where == Resources || a.Where == Probe) && templatePR:
		return "pr" // model-filled template
	}
	return "report-only"
}
