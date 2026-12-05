package ai

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestReconcileObjectFix(t *testing.T) {
	sym := func(changed string) contract.Symptom {
		return contract.Symptom{Target: contract.Target{Labels: map[string]string{labelTplChanged: changed, labelTplChangedContainer: "worker"}}}
	}
	probe := func() contract.Diagnosis {
		return contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "probe_misconfiguration", Layer: contract.L1Config},
			Fix: &contract.FixSpec{Plugin: "gitops", Op: "set-probe", Fields: map[string]any{"probe": "readiness", "period_seconds": 30.0}}}
	}
	d := probe()
	if !ReconcileObjectFix(&d, sym("probe")) || d.Fix.Op != "restore-probe" || d.Fix.Fields["probe"] != "readiness" {
		t.Fatalf("probe: %+v", d.Fix)
	}
	crash := func() contract.Diagnosis {
		return contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "crash_loop_bad_config", Layer: contract.L1Config}}
	}
	d = crash()
	if !ReconcileObjectFix(&d, sym("env")) || d.Fix == nil || d.Fix.Op != "restore-config" || d.Fix.Fields["container"] != "worker" {
		t.Fatalf("config: %+v", d.Fix)
	}
	// init container: changed by the release AND the pods stuck initializing → restore-config of that init container
	initSym := func(blocked string) contract.Symptom {
		return contract.Symptom{Target: contract.Target{Labels: map[string]string{labelTplChanged: "init_command", labelTplChangedContainer: "migrate",
			labelTplChangedInit: "1", labelInitBlocked: blocked}}}
	}
	d = crash()
	if !ReconcileObjectFix(&d, initSym("2")) || d.Fix == nil || d.Fix.Op != "restore-config" || d.Fix.Fields["container"] != "migrate" || d.Fix.Fields["init"] != true {
		t.Fatalf("init: %+v", d.Fix)
	}
	d = crash()
	if ReconcileObjectFix(&d, initSym("0")) || d.Fix != nil { // pods not stuck in Init: not this
		t.Fatalf("init not blocked: %+v", d.Fix)
	}
	// scheduling: only when kube_state says the scheduler's reasons point at the changed constraint
	sched := func(restore string) contract.Symptom {
		return contract.Symptom{Target: contract.Target{Labels: map[string]string{labelTplChanged: "node_selector", labelSchedRestore: restore, labelSchedRestoreFields: "node_selector"}}}
	}
	d = contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "scheduling_failure", Layer: contract.L1Config}}
	if !ReconcileObjectFix(&d, sched("1")) || d.Fix == nil || d.Fix.Op != "restore-scheduling" {
		t.Fatalf("scheduling: %+v", d.Fix)
	}
	d = contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "scheduling_failure", Layer: contract.L1Config}}
	if ReconcileObjectFix(&d, sched("0")) || d.Fix != nil { // node-side reason / constraint not the cause
		t.Fatalf("scheduling without restore: %+v", d.Fix)
	}
	// negatives: no recent release; the release changed something else (image only); another category
	for _, c := range []struct {
		d contract.Diagnosis
		s contract.Symptom
	}{
		{probe(), sym("none")}, {probe(), sym("image")}, {crash(), sym("resources")}, {crash(), contract.Symptom{}},
		{contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "cpu_saturation"}}, sym("env+probe")},
	} {
		d := c.d
		if ReconcileObjectFix(&d, c.s) {
			t.Errorf("changed: %s %v", c.d.Conclusion.Category, c.s.Target.Labels)
		}
	}
}
