package verifycheck

// Test helpers copied from internal/verify's verify_test.go (test files are not shared across packages).

import (
	"context"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

type reg map[string]port.Source

func (r reg) Get(n string) (port.Source, bool) { s, ok := r[n]; return s, ok }

func f(x float64) *float64 { return &x }

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }

var live = time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

func incident() port.Incident {
	l := live
	merged := live.Add(-10 * time.Minute)
	return port.Incident{
		ID:    "inc-1",
		State: verify.StateMerged,
		Symptom: contract.Symptom{Target: contract.Target{API: "inventory.consume-stock", Namespace: "remedy-lab",
			Labels: map[string]string{"procedure": "/inventory.inventory.v1.InventoryService/ConsumeStock"}}},
		Proposal: &contract.Proposal{ID: "hotspot-row-lock/inventory.consume-stock/2f9a", Category: "hotspot", Layer: contract.L2Spec,
			Diagnosis: contract.DiagnosisRef{By: "rule", Rule: "hotspot-row-lock"},
			Verify: &contract.VerifySpec{Source: "prometheus", Expect: "< 0.5", Within: "7d", Hold: "1h",
				Query: `histogram_quantile(0.99, sum by (le) (rate(rpc_request_duration_seconds_bucket{procedure="$label_procedure",namespace="$namespace"}[10m])))`}},
		PR:     &port.PR{ID: "3", URL: "local://inventory/3", State: "merged", MergedAt: &merged},
		LiveAt: &l,
	}
}

func runUntilDecided(t *testing.T, v *verify.Verifier, c *clock, inc port.Incident, step time.Duration, max int) verify.Decision {
	t.Helper()
	for i := 0; i < max; i++ {
		d, err := v.Check(context.Background(), inc)
		if err != nil {
			t.Fatal(err)
		}
		if d.Outcome != nil {
			return d
		}
		inc = d.Incident
		c.add(step)
	}
	t.Fatal("no decision")
	return verify.Decision{}
}
