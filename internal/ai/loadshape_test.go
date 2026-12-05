package ai

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestReconcileLoad(t *testing.T) {
	sym := func(kv ...string) contract.Symptom {
		l := map[string]string{labelReplicas: "2"}
		for i := 0; i < len(kv); i += 2 {
			l[kv[i]] = kv[i+1]
		}
		return contract.Symptom{Target: contract.Target{Labels: l}}
	}
	cpuFix := func(cat string) contract.Diagnosis {
		return contract.Diagnosis{Conclusion: &contract.Conclusion{Category: cat, Layer: contract.L1Config},
			Fix:        &contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.cpu": "2"}},
			Mitigation: &contract.Mitigation{Fix: contract.FixSpec{Plugin: "gitops", Op: "scale-out"}}}
	}
	// hotspot: no fix, no mitigation
	d := cpuFix("cpu_saturation")
	if !ReconcileLoad(&d, sym(labelLoadSkew, "7.5")) || d.Fix != nil || d.Mitigation != nil || !strings.Contains(d.Reason, "7.5") {
		t.Fatalf("hotspot: %+v", d)
	}
	// backlog: set-replicas instead of more CPU
	d = cpuFix("cpu_saturation")
	if !ReconcileLoad(&d, sym(labelLoadSkew, "1.1", labelBacklogGrowing, "1", labelBacklogMetric, "jobs_queue_depth")) ||
		d.Fix == nil || d.Fix.Op != "set-replicas" || d.Conclusion.Category != "traffic_spike" || !strings.Contains(d.Reason, "jobs_queue_depth") {
		t.Fatalf("backlog: %+v %+v", d.Conclusion, d.Fix)
	}
	// the suggested count wins over twice the current
	d = cpuFix("traffic_spike")
	ReconcileLoad(&d, sym(labelBacklogGrowing, "1", labelReplicasFit, "6"))
	if d.Fix == nil || d.Fix.Op != "set-replicas" {
		t.Fatalf("%+v", d.Fix)
	}
	// negatives: even load and no backlog; a backlog with set-replicas already; another category
	for _, c := range []struct {
		d contract.Diagnosis
		s contract.Symptom
	}{
		{cpuFix("cpu_saturation"), sym(labelLoadSkew, "1.2", labelBacklogGrowing, "0")},
		{contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "traffic_spike"}, Fix: &contract.FixSpec{Op: "set-replicas"}}, sym(labelBacklogGrowing, "1")},
		{cpuFix("resource_limit_misconfiguration"), sym(labelLoadSkew, "9")},
	} {
		d := c.d
		if ReconcileLoad(&d, c.s) {
			t.Errorf("changed: %+v", c.d.Conclusion)
		}
	}
}
