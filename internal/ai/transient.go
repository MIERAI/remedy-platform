package ai

import (
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// Disruption facts the kube_state context writes (kubestate.LabelDisrupted …; not imported, like the drift labels).
const (
	labelDisrupted = "remedy_k8s_disrupted"
	labelCrashLoop = "remedy_k8s_crashloop"
	labelRecovered = "remedy_k8s_recovered"
	labelLastExit  = "remedy_k8s_last_exit"
)

// ReconcileTransient: a diagnosis without a conclusion (or "unknown") of a workload whose pods were replaced or whose
// containers were killed around the symptom, and that is fully back now without any change, is a self-resolved
// disruption rather than an unknown: transient_pod_disruption (L0, nothing to fix; "check for an external disruption")
// — or graceful_termination_not_incident when the termination was a SIGTERM (exit 143). A crash loop (CrashLoopBackOff,
// repeated restarts) or a workload that is not back is left alone. Rule and AI diagnoses alike; true = changed.
func ReconcileTransient(d *contract.Diagnosis, s contract.Symptom) bool {
	if c := d.Conclusion; c != nil && c.Category != "unknown" {
		return false
	}
	l := s.Target.Labels
	if l[labelDisrupted] == "" || l[labelDisrupted] == "0" || l[labelCrashLoop] != "0" || l[labelRecovered] != "1" {
		return false
	}
	cat, cause := "transient_pod_disruption", i18n.T("ai.transient-cause", s.Target.Name, l[labelDisrupted])
	if l[labelLastExit] == "143" {
		cat, cause = "graceful_termination_not_incident", i18n.T("ai.graceful-cause", s.Target.Name)
	}
	conf := 0.6
	if d.Conclusion != nil {
		conf = max(conf, d.Conclusion.Confidence)
	}
	d.Conclusion = &contract.Conclusion{Category: cat, Layer: contract.L0NoFix, Cause: cause, Confidence: conf}
	d.Fix, d.Mitigation = nil, nil
	d.Reason = joinReason(d.Reason, i18n.T("ai.transient-reconciled", cat))
	return true
}
