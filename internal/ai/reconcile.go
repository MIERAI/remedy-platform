package ai

import (
	"strings"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

const labelDriftObjects = "remedy_k8s_drift_objects"

// ReconcileDrift (design §6.16): a bad_deployment conclusion — "a deployment introduced the fault" — about a workload
// whose live object the drift check found changed out of band shortly before (kube_state: it differs from what the
// repository declares, and the write was recent) is about a change that did not come through the pipeline: the
// repository is right, a rollback in git changes nothing. The conclusion becomes config_drift with the resync of
// that workload (its fix), no git rollback mitigation. Applies to rule and AI diagnoses alike; true = changed.
// A bad deploy that is in git (no drift on the workload) stays bad_deployment. The same for config_regression (a
// configuration change "through the repository" that the drift check shows was made around it).
func ReconcileDrift(d *contract.Diagnosis, s contract.Symptom) bool {
	c := d.Conclusion
	if c == nil || (c.Category != "bad_deployment" && c.Category != "config_regression") {
		return false
	}
	name := s.Target.Name
	if d.Target != nil && d.Target.Name != "" && (d.Target.Namespace == "" || d.Target.Namespace == s.Target.Namespace) {
		name = d.Target.Name
	}
	kind := ""
	for _, o := range strings.Split(s.Target.Labels[labelDriftObjects], "+") {
		k, n, ok := strings.Cut(o, "/")
		if ok && n == name && (k == "Deployment" || k == "StatefulSet") {
			kind = k
		}
	}
	if kind == "" {
		return false
	}
	cc := *c
	cc.Category, cc.Layer, cc.Origin = "config_drift", contract.L1Config, "out_of_band"
	cc.Cause = strings.TrimSpace(c.Cause + " " + i18n.T("ai.drift-reconciled-cause", kind, name))
	d.Conclusion = &cc
	d.Fix = &contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"kind": kind, "name": name}}
	d.Target = PlatformTarget(d.Fix, s)
	d.Mitigation = nil
	d.Reason = joinReason(d.Reason, i18n.T("ai.drift-reconciled", kind, name))
	if strays := axisrules.StrayDrives(s.Target.Labels, kind, name); len(strays) > 0 {
		// fixes_2026_12_14.stray_over_drift (the label is written only with it): a stray object re-applies the drift
		d.Fix, d.Target, d.ReportOnly = nil, nil, true
		d.Reason = joinReason(d.Reason, i18n.T("ai.stray-over-drift", kind, name, strings.Join(strays, ", ")))
	}
	return true
}
