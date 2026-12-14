package kubestate

import (
	"fmt"
	"log/slog"
	"sort"
)

// LAB ONLY: env values changed live as drift (action_policy.tier lab, decide.TierDiff.EnvValueDrift; design §6.22).
// The default tier keeps them evidence only (drift_env.go). With Provider.EnvValueDrift, every declared literal env
// value that differs live, or is not set live, becomes a diff of its workload's drift finding (a new finding when the
// workload had none), with the same "recent" rule as every other drift field (the object's last write). One drifted
// object then reaches the existing resync (rule drift-resync, axisrules.PlatformFix); two still give none.
//
// Diffs and labels name the variable only. The values keep their display rule: shown in the Drift line only when both
// look harmless (DriftFinding.Notes); otherwise nowhere. A reference (valueFrom) is never compared as a value and stays
// evidence only. The resync writes an annotation on the object, never a value.

// driftDiff: the drift diff of this change — names only.
func (e EnvChange) driftDiff() string {
	if e.Unset {
		return fmt.Sprintf("container %s env %s not set live (declared in the repository)", e.Container, e.Var)
	}
	return fmt.Sprintf("container %s env %s differs from the repository", e.Container, e.Var)
}

// driftNote: what the Drift line adds after the diff: the values when both are harmless (Shown), else nothing.
func (e EnvChange) driftNote() string {
	if e.Shown {
		return fmt.Sprintf(" = %s live (repository: %s)", e.Live, e.Desired)
	}
	return ""
}

// envAsDrift: the drift findings with the env changes added as diffs (references left out).
func envAsDrift(drift []DriftFinding, envs []EnvChange) []DriftFinding {
	for _, e := range envs {
		if e.Ref {
			continue
		}
		i := -1
		for j := range drift {
			if drift[j].Kind == e.Kind && drift[j].Name == e.Name {
				i = j
			}
		}
		if i < 0 {
			drift = append(drift, DriftFinding{Kind: e.Kind, Name: e.Name, ChangedAt: e.ChangedAt, Recent: e.Recent})
			i = len(drift) - 1
		}
		d := &drift[i]
		diff := e.driftDiff()
		d.Diffs = append(d.Diffs, diff)
		d.EnvVars = append(d.EnvVars, e.Container+"/"+e.Var)
		if n := e.driftNote(); n != "" {
			if d.Notes == nil {
				d.Notes = map[string]string{}
			}
			d.Notes[diff] = n
		}
	}
	sort.Slice(drift, func(i, j int) bool { return drift[i].Kind+"/"+drift[i].Name < drift[j].Kind+"/"+drift[j].Name })
	return drift
}

// logEnvDrift: every finding the lab tier made drift by env values is logged at WARN (names only, never a value).
func logEnvDrift(ns, symptom string, drift []DriftFinding) {
	for _, d := range drift {
		if len(d.EnvVars) > 0 {
			slog.Warn("LAB ONLY: action_policy.tier lab: env values changed live counted as drift",
				"namespace", ns, "symptom", symptom, "object", d.Kind+"/"+d.Name, "variables", d.EnvVars, "recent", d.Recent)
		}
	}
}

// coveredByDrift: this change is a diff of a recent drift finding (it is then written once, in the Drift line).
func (f Facts) coveredByDrift(e EnvChange) bool {
	if e.Ref {
		return false
	}
	for _, d := range f.RecentDrift() {
		if d.Kind != e.Kind || d.Name != e.Name {
			continue
		}
		for _, x := range d.EnvVars {
			if x == e.Container+"/"+e.Var {
				return true
			}
		}
	}
	return false
}

// evidenceEnvChanges: the recent env changes that are not part of a drift finding (printed as "Env changed live").
// Default tier: all of them (no finding has EnvVars).
func (f Facts) evidenceEnvChanges() []EnvChange {
	var out []EnvChange
	for _, e := range f.RecentEnvChanges() {
		if !f.coveredByDrift(e) {
			out = append(out, e)
		}
	}
	return out
}
