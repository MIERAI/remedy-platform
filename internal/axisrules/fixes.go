package axisrules

import (
	"github.com/MIERAI/remedy-platform/internal/decide"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Fixes: the decision switches of the 2026-12-14 fix parts. The server turns Origin, StrayOverDrift and DriftMemory on
// (server/fixparts.go; the former fixes_2026_12_14 group) and RevertOnlyCause with action_policy.revert_only_cause;
// zero = the decisions before them (the tests compare against it). They are carried on Facts (Facts.WithFixes) so every caller of ResolveFullIn / Decide reads the
// same switches as the facts they decide on.
type Fixes struct {
	// Origin: the origin check against a repository commit
	//   - the scheduling place's fix surface has every pod spec field the scheduler reads (schedulingSurfaceAll), not
	//     only the first few.
	// (Its context side, a rollout seen from the ReplicaSet / StatefulSet revision when no new pod started, is the
	// recent-change provider's; decide reads its label value "rollout" whatever the switch.)
	Origin bool
	// StrayOverDrift: a stray object that names the drifted object (kubestate LabelStrayDrives) wins over the drift:
	// no resync of that object (PlatformFix), the rule engine reports the stray instead of resyncing.
	StrayOverDrift bool
	// DriftMemory: a drift the kube_state context saw shortly before, on an object that matches the repository again
	// (kubestate LabelDriftRestored), still counts as the drift finding an out_of_band origin needs.
	DriftMemory bool
	// RevertOnlyCause: a revert of the repository commit (revert-change) is the action only when undoing the commit
	// removes just the cause (revertBeyondCause); a commit that is only part of the cause or only set up the condition
	// is reported (report-only, no other fix on that path). The origin is not changed by it.
	RevertOnlyCause bool
	// RevertUpstream: a revert-change may undo the repository commit of a workload the target depends on (the culprit),
	// when the platform's facts show that workload's commit and rollout (FactsOfUpstream; action_policy.revert_upstream).
	// Not part of Any (it changes no fact, only which workload a revert may act on).
	RevertUpstream bool
}

// Any: whether one of the switches is on.
func (x Fixes) Any() bool { return x.Origin || x.StrayOverDrift || x.DriftMemory || x.RevertOnlyCause }

// WithFixes: the facts read under the switches x.
func (f Facts) WithFixes(x Fixes) Facts {
	f.fx = x
	return f
}

// Labels of the kube_state context read with the switches (kubestate.LabelDriftRestored / LabelStrayDrives; not
// imported: decide does not depend on context providers; a test checks they agree). Written only with the switch on.
const (
	labelDriftRestored = "remedy_k8s_drift_restored"
	labelStrayDrives   = "remedy_k8s_stray_drives"
)

// schedulingSurfaceAll: every pod spec field the scheduler reads when it places a pod (Kubernetes PodSpec: node
// selection, affinity, taints, priority and preemption, topology spread, scheduling gates, runtime class and its
// overhead, resource claims, resources and volumes) — the scheduling place's fix surface with Fixes.Origin.
var schedulingSurfaceAll = []string{"nodeSelector", "nodeName", "affinity", "tolerations", "topologySpreadConstraints",
	"schedulingGates", "priorityClassName", "priority", "preemptionPolicy", "schedulerName", "runtimeClassName", "overhead",
	"resourceClaims", "resources", "volumes", "replicas"}

// surface: the fix surface of w under the facts' switches.
func (f Facts) surface(w decide.Where) ([]string, bool) {
	if f.fx.Origin && w == decide.Scheduling {
		return schedulingSurfaceAll, true
	}
	s, ok := fixSurface[w]
	return s, ok
}

// FixSurfaceIn: FixSurface under the switches x (a copy; nil = the place has no field surface).
func FixSurfaceIn(x Fixes, w decide.Where) []string {
	s, _ := Facts{fx: x}.surface(w)
	return append([]string(nil), s...)
}

// StrayDrives: the stray objects the kube_state context found naming the drifted object kind/name ("Kind/name"), from
// the label LabelStrayDrives ("<stray>><drifted>" pairs, "+"-joined). Empty without the label.
func StrayDrives(labels map[string]string, kind, name string) []string {
	var out []string
	for _, p := range strings.Split(labels[labelStrayDrives], "+") {
		stray, drifted, ok := strings.Cut(p, ">")
		if ok && drifted == kind+"/"+name && stray != "" {
			out = append(out, stray)
		}
	}
	return out
}

// strayDrivesDrift: the one drifted object of a resync (labels) is named by a stray object (StrayOverDrift).
func strayDrivesDrift(s contract.Symptom) bool {
	l := s.Target.Labels
	return len(StrayDrives(l, l[labelDriftKind], l[labelDriftName])) > 0
}

// perContainerWheres: places whose fix surface is fields of one container (RevertOnlyCause: a whole container added or
// removed is outside their surface).
var perContainerWheres = map[decide.Where]bool{decide.StartupConfig: true, decide.RuntimeConfig: true, decide.Credentials: true,
	decide.Probe: true, decide.Image: true, decide.Code: true}

// wholeContainer: the path adds or removes a whole container ("containers[X]", "initContainers[X]", nothing after).
func wholeContainer(path string) bool {
	for _, pre := range []string{"containers[", "initContainers["} {
		if rest, ok := strings.CutPrefix(path, pre); ok && strings.HasSuffix(rest, "]") && !strings.Contains(rest[:len(rest)-1], "]") {
			return true
		}
	}
	return false
}

// configReadWheres: the places where the configuration the target reads (env, mounted ConfigMaps / Secrets) can be the
// cause: the only ones revert_only_cause's "only a condition" case applies to.
var configReadWheres = map[decide.Where]bool{decide.StartupConfig: true, decide.RuntimeConfig: true, decide.Credentials: true}

// OnlyCondition (RevertOnlyCause; false with it off): the "only a condition" case of revertBeyondCause for place w —
// w is one where the read configuration can be the cause and the referenced-configuration check did not confirm it is
// the commit's. Callers use it to say why a revert became report-only.
func (f Facts) OnlyCondition(w decide.Where) bool {
	return f.fx.RevertOnlyCause && configReadWheres[w] && f.configNotFromRepo()
}

// revertBeyondCause (RevertOnlyCause; false with it off): reverting the commit for a fault of place w would not remove
// just the cause —
//   - extra changes: a change the partial revert would undo (FaultRelated) is outside w's fix surface (for a
//     per-container place a whole container added or removed counts as outside): the revert undoes more than the cause;
//   - only a condition (OnlyCondition): for a place where the configuration the target reads can be the cause
//     (configReadWheres), that configuration was not confirmed to be the commit's (a referenced ConfigMap / Secret
//     written outside the repository after it, or not known: configNotFromRepo): the commit set up the condition, the
//     value came from outside. At any other place (scheduling, image, probe, resources, …) the references are not the
//     cause and this case never applies.
//
// Not known counts as more than the cause (report-only when unsure): no paths for the commit (not recorded, or the list
// was cut: FactsOfTarget leaves CommitPaths nil), or a path that does not say what changed ("…", "(object)").
func (f Facts) revertBeyondCause(w decide.Where) bool {
	if !f.fx.RevertOnlyCause {
		return false
	}
	if f.OnlyCondition(w) || len(f.CommitPaths) == 0 {
		return true
	}
	surface, _ := f.surface(w)
	for _, p := range f.CommitPaths {
		if p == "…" || p == "(object)" {
			return true
		}
		if !FaultRelated(p) {
			continue // kept by the partial revert
		}
		if (perContainerWheres[w] && wholeContainer(p)) || !pathFits(p, surface) {
			return true
		}
	}
	return false
}
