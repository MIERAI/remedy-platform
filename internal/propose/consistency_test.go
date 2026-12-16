package propose

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

type valSrc map[string]float64 // substring of the query → value

func (v valSrc) Name() string { return "prometheus" }
func (v valSrc) Query(_ context.Context, q port.Query) (port.Result, error) {
	for k, x := range v {
		if strings.Contains(q.Expr, k) {
			x := x
			return port.Result{Value: &x, Series: 1}, nil
		}
	}
	return port.Result{}, nil
}

type oneSrc struct{ s port.Source }

func (o oneSrc) Get(string) (port.Source, bool) { return o.s, true }

func TestConsistency(t *testing.T) {
	s := contract.Symptom{Target: contract.Target{Namespace: "shop", Name: "web"}}
	mem := contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "256Mi"}}
	cpu := contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.cpu": "1"}}
	reps := contract.FixSpec{Plugin: "gitops", Op: "set-replicas", Value: 4.0}
	// a CPU-throttled target: more memory is inconsistent, more CPU / replicas are fine
	c := &Consistency{Sources: oneSrc{valSrc{"cfs_throttled": 0.6, "OOMKilled": 0, "working_set": 0.3}}, Checks: DefaultConsistency("prometheus")}
	if why, err := c.Check(context.Background(), s, mem); err != nil || !strings.Contains(why, "对不上") {
		t.Fatalf("memory raise on a CPU symptom: %q %v", why, err)
	}
	for _, f := range []contract.FixSpec{cpu, reps} {
		if why, err := c.Check(context.Background(), s, f); err != nil || why != "" {
			t.Fatalf("%s: %q %v", f.Op, why, err)
		}
	}
	// an OOM-killed target: the memory raise is consistent
	c = &Consistency{Sources: oneSrc{valSrc{"OOMKilled": 1}}, Checks: DefaultConsistency("prometheus")}
	if why, _ := c.Check(context.Background(), s, mem); why != "" {
		t.Fatal(why)
	}
	if why, _ := c.Check(context.Background(), s, contract.FixSpec{Plugin: "gitops", Op: "rollback"}); why != "" {
		t.Fatal("rollback has no signal check here")
	}
	if got := strings.Join(Signals(contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "1", "requests.cpu": "1"}}), ","); got != "cpu,memory" {
		t.Fatal(got)
	}
	var nilC *Consistency
	if why, err := nilC.Check(context.Background(), s, mem); why != "" || err != nil {
		t.Fatal("nil checker passes")
	}
}

func TestCheckCategoryTrafficSpike(t *testing.T) {
	c := &Consistency{}
	sym := func(ratio string) contract.Symptom {
		s := contract.Symptom{Target: contract.Target{Labels: map[string]string{}}}
		if ratio != "-" {
			s.Target.Labels["remedy_load_ratio_now"] = ratio
		}
		return s
	}
	if why := c.CheckCategory(sym("1"), "traffic_spike"); !strings.Contains(why, "1 倍") {
		t.Fatalf("flat traffic: %q", why)
	}
	for _, x := range []struct{ ratio, cat string }{{"4.2", "traffic_spike"}, {"-", "traffic_spike"}, {"", "traffic_spike"}, {"1", "cpu_saturation"}} {
		if why := c.CheckCategory(sym(x.ratio), x.cat); why != "" {
			t.Fatalf("%v: %q", x, why)
		}
	}
	if (*Consistency)(nil).CheckCategory(sym("1"), "traffic_spike") != "" {
		t.Fatal("nil consistency checks nothing")
	}
}
