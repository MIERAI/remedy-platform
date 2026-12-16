package verifycheck

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// byWorkload: restarts only for the pods of one workload.
type byWorkload struct {
	restarting string
	asked      []string
}

func (b *byWorkload) Name() string { return "prometheus" }
func (b *byWorkload) Query(_ context.Context, q port.Query) (port.Result, error) {
	b.asked = append(b.asked, q.Expr)
	if strings.Contains(q.Expr, "restarts_total") && strings.Contains(q.Expr, b.restarting+"-") {
		return port.Result{Value: f(2)}, nil
	}
	return port.Result{Value: f(0)}, nil
}
func (b *byWorkload) Vector(context.Context, string, time.Time) ([]prometheus.Sample, error) {
	return nil, nil
}

// A revert of an upstream workload's commit (action_policy.revert_upstream): the reverted workload is checked too, and
// its findings say which workload; any other proposal checks only the symptom's workload, as before.
func TestHealthChecksRevertedUpstream(t *testing.T) {
	inc := incident()
	inc.Symptom = contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web"}}
	inc.Proposal = &contract.Proposal{Change: contract.FixSpec{Plugin: "gitops", Op: "revert-change", Fields: map[string]any{"kind": "StatefulSet", "name": "postgres"}},
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "postgres"}}
	now := live.Add(2 * time.Minute)
	src := &byWorkload{restarting: "postgres"}
	r, err := (&Health{}).Check(context.Background(), src, inc, now)
	if err != nil || r.OK || len(r.Findings) != 1 || !strings.Contains(r.Findings[0], "postgres") {
		t.Fatalf("%+v %v", r, err)
	}
	// the symptom's own workload restarting is found as before
	src = &byWorkload{restarting: "web"}
	if r, _ := (&Health{}).Check(context.Background(), src, inc, now); r.OK || len(r.Findings) != 1 || strings.Contains(r.Findings[0], "postgres") {
		t.Fatalf("web: %+v", r)
	}
	// a revert-change of the symptom's own workload (or any other op): postgres is never asked about
	for _, p := range []contract.Proposal{
		{Change: contract.FixSpec{Plugin: "gitops", Op: "revert-change"}, Target: inc.Symptom.Target},
		{Change: contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"kind": "Deployment", "name": "postgres"}},
			Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "postgres"}},
		{Change: contract.FixSpec{Plugin: "gitops", Op: "revert-change"}, Target: contract.Target{Kind: "k8s-workload", Namespace: "other", Name: "postgres"}},
	} {
		inc.Proposal = &p
		src = &byWorkload{restarting: "postgres"}
		r, err := (&Health{}).Check(context.Background(), src, inc, now)
		if err != nil || !r.OK || strings.Contains(strings.Join(src.asked, "\n"), "postgres") {
			t.Fatalf("%s: %+v %v", p.Change.Op, r, err)
		}
	}
}
