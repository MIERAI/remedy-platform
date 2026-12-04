package ai

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestReconcileDrift(t *testing.T) {
	sym := func(drift string) contract.Symptom {
		return contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "geo",
			Labels: map[string]string{"remedy_k8s_drift": "1", labelDriftObjects: drift}}}
	}
	bad := func() contract.Diagnosis {
		return contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "bad_deployment", Layer: contract.L3Code, Cause: "new image crashes"},
			Mitigation: &contract.Mitigation{Fix: contract.FixSpec{Plugin: "gitops", Op: "rollback"}}}
	}
	// the crash-looping workload's image was changed out of band: config_drift + resync, no git rollback
	d := bad()
	if !ReconcileDrift(&d, sym("Deployment/geo+Service/front")) {
		t.Fatal("not reconciled")
	}
	if d.Conclusion.Category != "config_drift" || d.Conclusion.Layer != contract.L1Config || d.Fix == nil || d.Fix.Op != "resync" ||
		d.Fix.Fields["name"] != "geo" || d.Mitigation != nil || d.Target != nil || d.Reason == "" {
		t.Fatalf("%+v %+v", d.Conclusion, d)
	}
	// negative: a bad deploy that is in git (no drift on this workload) stays bad_deployment
	for _, drift := range []string{"none", "Deployment/other", "Service/geo", ""} {
		d := bad()
		if ReconcileDrift(&d, sym(drift)) || d.Conclusion.Category != "bad_deployment" || d.Mitigation == nil {
			t.Errorf("drift %q: reconciled", drift)
		}
	}
	// other categories are left alone
	d = contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "crash_loop_bad_config", Layer: contract.L1Config}}
	if ReconcileDrift(&d, sym("Deployment/geo")) {
		t.Error("crash_loop_bad_config reconciled")
	}
}
