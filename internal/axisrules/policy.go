package axisrules

import (
	"strconv"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

// Drift facts the kube_state context writes (kubestate.LabelDrift*; not imported: decide does not depend on
// context providers).
const (
	labelDrift        = "remedy_k8s_drift"
	labelDriftKind    = "remedy_k8s_drift_kind"
	labelDriftName    = "remedy_k8s_drift_name"
	labelDriftObjects = "remedy_k8s_drift_objects"
	labelPodMutated   = "remedy_k8s_pod_mutated"
)

// PlatformFix: the fix of a category the platform builds from its own facts, never from the model's parameters:
// config_drift → gitops resync of the one object the drift check found (design §6.16). nil when the facts do not
// name exactly one object. A drift that includes env values changed live (EnvDrift) is resynced only in a tier whose
// difference table allows it (TierDiff.EnvValueDrift); in the default tier env values are evidence only.
func PlatformFix(t decide.Tier, c *contract.Conclusion, s contract.Symptom) *contract.FixSpec {
	if c == nil || !decide.For(c.Category).Resync {
		return nil
	}
	l := s.Target.Labels
	if l[labelDrift] != "1" || l[labelDriftKind] == "" || l[labelDriftName] == "" {
		return nil
	}
	if EnvDrift(l) && !t.Diff().EnvValueDrift {
		return nil
	}
	if strayDrivesDrift(s) { // only with fixes_2026_12_14.stray_over_drift (the label): a stray object re-applies it
		return nil
	}
	return &contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"kind": l[labelDriftKind], "name": l[labelDriftName]}}
}

// labelDriftEnv: kube_state's count of declared env values changed live among the recent drift diffs
// (kubestate.LabelDriftEnv). Written only by a provider that counts them as drift (TierDiff.EnvValueDrift), and only
// when there are some.
const labelDriftEnv = "remedy_k8s_drift_env"

// EnvDrift: the drift facts include env values changed live (only a provider with TierDiff.EnvValueDrift writes it).
func EnvDrift(labels map[string]string) bool {
	n, err := strconv.Atoi(labels[labelDriftEnv])
	return err == nil && n >= 1
}
