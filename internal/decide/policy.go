package decide

import (
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// Policy: what the platform does for a conclusion of one category.
type Policy struct {
	// FixTemplates: the fix templates (package ai) a model fills, in preference order.
	FixTemplates []string
	// Mitigation: the gitops mitigation op the platform adds by itself when its facts allow it (rollback needs
	// the recent-change record).
	Mitigation string
	// Manual: no automatic fix or mitigation; the model's are ignored and ManualAction says what a human does.
	Manual bool
	// Resync: the fix is a gitops resync of the one object the drift check found (PlatformFix).
	Resync bool
}

// Policies: by 1.1 category. A category without an entry has no platform-side action (the model's FixSpec, if
// any, is validated by package ai as before).
var Policies = map[string]Policy{
	"probe_misconfiguration":          {FixTemplates: []string{"set-probe", "restore-probe"}},
	"resource_limit_misconfiguration": {FixTemplates: []string{"set-resources"}},
	"cpu_saturation":                  {FixTemplates: []string{"set-cpu"}},
	"traffic_spike":                   {FixTemplates: []string{"set-replicas"}},
	"bad_deployment":                  {Mitigation: "rollback"},
	"image_config_error":              {Mitigation: "rollback"},
	"auth_credential_failure":         {Manual: true},
	"config_drift":                    {Resync: true},
}

// For: the policy of a category. The new names have none of their own: what the platform does for them follows
// from their axes (Decide), not from the 1.1 category they are scored as.
func For(category string) Policy { return Policies[category] }

// FixTemplates: category → templates, for every category that has templates (a fresh map).
func FixTemplates() map[string][]string {
	m := map[string][]string{}
	for c, p := range Policies {
		if len(p.FixTemplates) > 0 {
			m[c] = append([]string(nil), p.FixTemplates...)
		}
	}
	return m
}

// MitigationOps: category → mitigation op, for every category that has one (a fresh map).
func MitigationOps() map[string]string {
	m := map[string]string{}
	for c, p := range Policies {
		if p.Mitigation != "" {
			m[c] = p.Mitigation
		}
	}
	return m
}

// ManualCategories: the manual categories (a fresh map).
func ManualCategories() map[string]bool {
	m := map[string]bool{}
	for c, p := range Policies {
		if p.Manual {
			m[c] = true
		}
	}
	return m
}

// ManualAction: the human action of a manual category ("" = not manual).
func ManualAction(category string) string {
	if !For(category).Manual {
		return ""
	}
	switch category {
	case "auth_credential_failure":
		return i18n.T("manual.auth-credential")
	}
	return ""
}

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
func PlatformFix(t Tier, c *contract.Conclusion, s contract.Symptom) *contract.FixSpec {
	if c == nil || !For(c.Category).Resync {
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
