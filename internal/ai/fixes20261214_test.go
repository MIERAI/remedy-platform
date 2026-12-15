package ai

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// A bad_deployment reconciled to config_drift gets no resync when a stray object names the drifted workload.
func TestReconcileDriftStray(t *testing.T) {
	s := contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "geo",
		Labels: map[string]string{"remedy_k8s_drift": "1", labelDriftObjects: "Deployment/geo", "remedy_k8s_stray_drives": "CronJob/x>Deployment/geo"}}}
	d := contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "bad_deployment", Layer: contract.L3Code}}
	if !ReconcileDrift(&d, s) || d.Fix != nil || !d.ReportOnly || d.Conclusion.Category != "config_drift" {
		t.Fatalf("%+v %+v", d.Conclusion, d)
	}
	s.Target.Labels["remedy_k8s_stray_drives"] = "CronJob/x>Deployment/other"
	d = contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "bad_deployment", Layer: contract.L3Code}}
	if !ReconcileDrift(&d, s) || d.Fix == nil || d.Fix.Op != "resync" || d.ReportOnly {
		t.Fatalf("other object: %+v", d)
	}
}
