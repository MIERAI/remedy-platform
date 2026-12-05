package server

import (
	"context"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
)

func diagWith(op string, conf float64) *contract.Diagnosis {
	return &contract.Diagnosis{Schema: contract.SchemaDiagnosis, By: "rule",
		Conclusion: &contract.Conclusion{Category: "bad_deployment", Layer: contract.L1Config, Confidence: conf},
		Fix:        &contract.FixSpec{Plugin: "gitops", Op: op, Fields: map[string]any{}},
		Verify:     &contract.VerifySpec{Source: "prometheus", Query: "up", Expect: ">= 1", Within: "1h", Hold: "5m"}}
}

// An object-state fix (rollback) with at least the confidence of an in-flight symptom fix (set-resources) on the same
// workload withdraws it and gets proposed; a lower-confidence one, or another symptom fix, waits.
func TestObjectStateFixSupersedesSymptomFix(t *testing.T) {
	for _, tc := range []struct {
		name      string
		op        string
		conf      float64
		withdrawn bool
	}{
		{"rollback, same confidence", "rollback", 0.9, true},
		{"rollback, lower confidence", "rollback", 0.5, false},
		{"another symptom fix", "set-replicas", 0.95, false},
	} {
		g := newCascadeRig(t, Options{})
		ctx := context.Background()
		now := g.clock.now()
		live := now.Add(-2 * time.Minute)
		old := port.Incident{ID: "inc-old", Symptom: sym("old", intake.KindAvailabilityBurn, "shop", "api", -10*time.Minute), State: StateVerifying,
			Diagnosis: diagWith("set-resources", 0.9), LiveAt: &live, CreatedAt: now, UpdatedAt: now,
			Proposal: &contract.Proposal{ID: "resource/api/1", Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "api"},
				Change: contract.FixSpec{Plugin: "gitops", Op: "set-resources"}}}
		cand := port.Incident{ID: "inc-new", Symptom: sym("new", intake.KindCrashLoop, "shop", "api", 0), State: StateDiagnosed,
			Diagnosis: diagWith(tc.op, tc.conf), CreatedAt: now, UpdatedAt: now}
		for _, inc := range []port.Incident{old, cand} {
			if err := g.store.PutIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
		}
		r := Report{}
		if err := g.s.act(ctx, &r, now); err != nil {
			t.Fatal(err)
		}
		o, _ := g.store.GetIncident(ctx, "inc-old")
		n, _ := g.store.GetIncident(ctx, "inc-new")
		if tc.withdrawn {
			if o.State != StateDiagnosing || len(o.PreviousFixes) != 1 || n.State != StatePROpen {
				t.Errorf("%s: old %s (%v), new %s", tc.name, o.State, o.PreviousFixes, n.State)
			}
		} else if o.State != StateVerifying || n.State != StateDiagnosed {
			t.Errorf("%s: old %s, new %s", tc.name, o.State, n.State)
		}
	}
}
