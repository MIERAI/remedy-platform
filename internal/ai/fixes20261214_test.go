package ai

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
)

// fixes_2026_12_14.origin reaches the model's conclusion through Diagnoser.Fixes: a database-internals out_of_band is
// not cut by the referenced-configuration check of an unrelated workload commit with the switch, and is without it.
func TestApplyAxesFixesOrigin(t *testing.T) {
	sym := contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Name: "web", Labels: map[string]string{
		contract.LabelChange: "restart", contract.LabelChangeGitops: "1", "remedy_change_config_refs": "1",
		contract.LabelRepoCommitPaths: "containers[web].env[X]"}}}
	diag := func() *contract.Diagnosis {
		return &contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "db_latency", Where: "db_internal", Origin: "out_of_band", Layer: contract.L1Config}}
	}
	off := diag()
	(&Diagnoser{}).applyAxes(off, sym)
	if off.Conclusion.Origin != "unknown" {
		t.Fatalf("off: %+v", off.Conclusion)
	}
	on := diag()
	(&Diagnoser{Fixes: axisrules.Fixes{Origin: true}}).applyAxes(on, sym)
	if on.Conclusion.Origin != "out_of_band" || !on.ReportOnly {
		t.Fatalf("on: %+v %v", on.Conclusion, on.ReportOnly)
	}
}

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
