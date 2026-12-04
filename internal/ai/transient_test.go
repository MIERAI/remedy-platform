package ai

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestReconcileTransient(t *testing.T) {
	sym := func(disrupted, crash, recovered, exit string) contract.Symptom {
		return contract.Symptom{Target: contract.Target{Name: "geo", Labels: map[string]string{
			labelDisrupted: disrupted, labelCrashLoop: crash, labelRecovered: recovered, labelLastExit: exit}}}
	}
	unknown := func() contract.Diagnosis {
		return contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "unknown", Layer: contract.L0NoFix}}
	}
	d := unknown()
	if !ReconcileTransient(&d, sym("2", "0", "1", "137")) || d.Conclusion.Category != "transient_pod_disruption" || d.Conclusion.Layer != contract.L0NoFix {
		t.Fatalf("%+v", d.Conclusion)
	}
	d = contract.Diagnosis{} // no conclusion at all
	if !ReconcileTransient(&d, sym("1", "0", "1", "")) || d.Conclusion.Category != "transient_pod_disruption" {
		t.Fatal("no conclusion not reconciled")
	}
	d = unknown() // SIGTERM: the existing category
	if !ReconcileTransient(&d, sym("1", "0", "1", "143")) || d.Conclusion.Category != "graceful_termination_not_incident" {
		t.Fatalf("%+v", d.Conclusion)
	}
	// negatives: a recurring crash loop, not recovered, nothing disrupted, no kube_state facts, a real conclusion
	for _, s := range []contract.Symptom{sym("3", "1", "1", "1"), sym("1", "0", "0", "137"), sym("0", "0", "1", ""), {}} {
		d := unknown()
		if ReconcileTransient(&d, s) || d.Conclusion.Category != "unknown" {
			t.Errorf("%v reconciled", s.Target.Labels)
		}
	}
	d = contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "crash_loop_bad_config", Layer: contract.L1Config}}
	if ReconcileTransient(&d, sym("2", "0", "1", "1")) {
		t.Error("a real conclusion reconciled")
	}
}
