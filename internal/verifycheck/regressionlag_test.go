package verifycheck

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

// lagSrc: the before-set is returned only for a range ending at atMerge (an alert that went pending in the last
// minute before the merge) or always (atMerge zero); restarts before the merge for the pods of `restarting`.
type lagSrc struct {
	before, after []prometheus.Sample
	atMerge       time.Time
	restarting    string
}

func (s *lagSrc) Name() string { return "prometheus" }
func (s *lagSrc) Query(_ context.Context, q port.Query) (port.Result, error) {
	switch {
	case strings.Contains(q.Expr, "restarts_total"):
		if s.restarting != "" && q.At.Before(live) && strings.Contains(q.Expr, s.restarting+"-") {
			return port.Result{Value: f(3)}, nil
		}
		return port.Result{Value: f(0)}, nil
	case strings.HasPrefix(q.Expr, "max(ALERTS{"):
		return port.Result{Value: f(0)}, nil
	}
	return port.Result{Value: f(0.05)}, nil
}
func (s *lagSrc) Vector(_ context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	switch {
	case strings.HasPrefix(expr, "max_over_time(ALERTS{"):
		if s.atMerge.IsZero() || at.Equal(s.atMerge) {
			return s.before, nil
		}
		return nil, nil
	case strings.HasPrefix(expr, "ALERTS{"):
		return s.after, nil
	}
	return nil, nil
}

var lagOn = Regression{LagAware: true}

func check(t *testing.T, r Regression, src port.Source, inc port.Incident, now time.Time) verify.RegressionResult {
	t.Helper()
	rr, err := r.Check(context.Background(), src, inc, now)
	if err != nil {
		t.Fatal(err)
	}
	return rr
}

// Rule 1: an alert that went pending between one minute before the merge and the merge (the original fault's crash
// loop reaching its for: as the fix merged) is pre-existing with the switch on; off, it is new as before. An alert
// absent from the whole before-range stays new.
func TestRegressionLagPendingUpToMerge(t *testing.T) {
	inc := cpuFixOnCrashingWorkload()
	merge := *inc.PR.MergedAt
	inc.Symptom.StartsAt = merge.Add(-8 * time.Minute)
	crash := alert("KubePodCrashLooping", "pod", "api-7d9f8c6b5d-x2k4p")
	src := &lagSrc{atMerge: merge, before: []prometheus.Sample{crash}, after: []prometheus.Sample{crash}}
	now := live.Add(time.Minute)
	if rr := check(t, Regression{}, src, inc, now); !reflect.DeepEqual(rr.New, []string{"KubePodCrashLooping/api"}) {
		t.Fatalf("off: %+v", rr)
	}
	if rr := check(t, lagOn, src, inc, now); len(rr.New) != 0 || rr.Before != 1 {
		t.Fatalf("on: %+v", rr)
	}
	src.before = nil
	if rr := check(t, lagOn, src, inc, now); !reflect.DeepEqual(rr.New, []string{"KubePodCrashLooping/api"}) {
		t.Fatalf("on, not before: %+v", rr)
	}
	if w := beforeWindow(inc.Symptom.StartsAt, merge); w != 13*time.Minute {
		t.Errorf("window %s", w)
	}
	if w := beforeWindow(time.Time{}, merge); w != 2*time.Minute {
		t.Errorf("no start: %s", w)
	}
}

// Rule 2: a revert redirected to an upstream workload (revert_upstream): that workload's alerts are own — restarting
// before the merge, its crash loop after it is the fault's, not a regression. Not redirected: new. A `workload`
// label names the workload of a non-SLO alert; another workload's stays new.
func TestRegressionLagOwnWorkloads(t *testing.T) {
	inc := incident()
	inc.Symptom = contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web"},
		Labels: map[string]string{"alertname": "ErrorBudgetBurn", "slo": "web-availability", "workload": "web"}}
	inc.Proposal = &contract.Proposal{Change: contract.FixSpec{Plugin: "gitops", Op: "revert-change", Fields: map[string]any{"kind": "StatefulSet", "name": "postgres"}},
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "postgres"}}
	src := &lagSrc{restarting: "postgres", after: []prometheus.Sample{alert("KubePodCrashLooping", "pod", "postgres-0")}}
	now := live.Add(time.Minute)
	if rr := check(t, Regression{}, src, inc, now); len(rr.New) != 1 {
		t.Fatalf("off: %+v", rr)
	}
	if rr := check(t, lagOn, src, inc, now); len(rr.New) != 0 {
		t.Fatalf("on, upstream: %+v", rr)
	}
	other := inc
	other.Proposal = &contract.Proposal{Change: contract.FixSpec{Plugin: "gitops", Op: "revert-change"}, Target: inc.Symptom.Target}
	if rr := check(t, lagOn, src, other, now); !reflect.DeepEqual(rr.New, []string{"KubePodCrashLooping/postgres"}) {
		t.Fatalf("on, not redirected: %+v", rr)
	}
	// the workload label (non-SLO)
	src = &lagSrc{restarting: "web", after: []prometheus.Sample{alert("HighErrorRate", "workload", "web"), alert("HighErrorRate", "workload", "cart", "service", "cart")}}
	if rr := check(t, lagOn, src, other, now); !reflect.DeepEqual(rr.New, []string{"HighErrorRate/cart"}) {
		t.Fatalf("on, workload label: %+v", rr)
	}
}

// Rule 3: a new SLO burn alert waits out the lag period after the fix went live (default 6m, configurable); still
// firing after it, it is new. An SLO alert of the own, unhealthy workload is not excluded as own (the health check
// does not look at SLO alerts): it waits and then counts. A new non-SLO alert does not wait.
func TestRegressionLagSLOWaits(t *testing.T) {
	inc := cpuFixOnCrashingWorkload()
	burn := alert("ErrorBudgetBurn", "slo", "worker-latency", "workload", "worker")
	src := &lagSrc{restarting: "worker", after: []prometheus.Sample{burn, alert("KubePodNotReady", "pod", "api-7d9f8c6b5d-x2k4p")}}
	rr := check(t, lagOn, src, inc, live.Add(5*time.Minute))
	if !reflect.DeepEqual(rr.Waiting, []string{"ErrorBudgetBurn/worker-latency"}) || !reflect.DeepEqual(rr.New, []string{"KubePodNotReady/api"}) {
		t.Fatalf("within the lag: %+v", rr)
	}
	if rr = check(t, lagOn, src, inc, live.Add(6*time.Minute)); len(rr.Waiting) != 0 || len(rr.New) != 2 {
		t.Fatalf("after the lag: %+v", rr)
	}
	if rr = check(t, Regression{LagAware: true, Lag: 2 * time.Minute}, src, inc, live.Add(3*time.Minute)); len(rr.Waiting) != 0 || len(rr.New) != 2 {
		t.Fatalf("lag 2m: %+v", rr)
	}
	if rr = check(t, Regression{}, src, inc, live.Add(time.Minute)); len(rr.Waiting) != 0 || len(rr.New) != 2 {
		t.Fatalf("off: %+v", rr)
	}
}

// Through the verifier: a lagging burn that stops within the lag period → resolved (off: regressed, the false revert
// of the evidence); one that keeps firing → regressed after the lag, never resolved before it; an unrelated new alert
// → regressed as before.
func TestRegressionLagVerifier(t *testing.T) {
	run := func(r Regression, src *lagSrc, stopAt time.Duration) verify.Decision {
		t.Helper()
		c := &clock{t: live.Add(30 * time.Second)}
		v := &verify.Verifier{Sources: reg{"prometheus": src}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Regression: r}
		inc := cpuFixOnCrashingWorkload()
		after := src.after
		for i := 0; i < 40; i++ {
			if stopAt > 0 && c.t.Sub(live) >= stopAt {
				src.after = nil
			}
			d, err := v.Check(context.Background(), inc)
			if err != nil {
				t.Fatal(err)
			}
			if d.Outcome != nil {
				src.after = after
				return d
			}
			inc = d.Incident
			c.add(30 * time.Second)
		}
		t.Fatal("no decision")
		return verify.Decision{}
	}
	burn := func() *lagSrc {
		return &lagSrc{after: []prometheus.Sample{alert("ErrorBudgetBurn", "slo", "web-availability", "workload", "web")}}
	}
	if d := run(Regression{}, burn(), 4*time.Minute); d.Outcome.State != contract.OutcomeRegressed {
		t.Fatalf("off: %s %s", d.Outcome.State, d.Outcome.Note)
	}
	d := run(lagOn, burn(), 4*time.Minute)
	if d.Outcome.State != contract.OutcomeResolved || d.Outcome.At.Before(live.Add(6*time.Minute)) {
		t.Fatalf("on, stops: %s at %s %s", d.Outcome.State, d.Outcome.At, d.Outcome.Note)
	}
	d = run(lagOn, burn(), 0)
	if d.Outcome.State != contract.OutcomeRegressed || d.Outcome.At.Before(live.Add(8*time.Minute)) || !strings.Contains(d.Outcome.Note, "ErrorBudgetBurn/web-availability") {
		t.Fatalf("on, keeps firing: %s at %s %s", d.Outcome.State, d.Outcome.At, d.Outcome.Note)
	}
	d = run(lagOn, &lagSrc{after: []prometheus.Sample{alert("KubePodCrashLooping", "pod", "api-7d9f8c6b5d-x2k4p")}}, 0)
	if d.Outcome.State != contract.OutcomeRegressed || d.Outcome.At.After(live.Add(3*time.Minute)) {
		t.Fatalf("on, unrelated: %s at %s %s", d.Outcome.State, d.Outcome.At, d.Outcome.Note)
	}
}

// Switch off: the zero watch is the plain one, result for result.
func TestRegressionLagOffUnchanged(t *testing.T) {
	inc := cpuFixOnCrashingWorkload()
	inc.Symptom.StartsAt = live.Add(-20 * time.Minute)
	for _, src := range []port.Source{
		&nsSrc{before: []prometheus.Sample{alert("CPUThrottlingHigh", "pod", "worker-55f8776f8-59xf2")},
			after: []prometheus.Sample{alert("KubePodCrashLooping", "pod", "api-7d9f8c6b5d-x2k4p"), alert("ErrorBudgetBurn", "slo", "x", "workload", "worker")}},
		&nsSrc{restartsBefore: 4, after: []prometheus.Sample{alert("KubePodCrashLooping", "pod", "worker-57f4d47496-7n7qh")}},
		&lagSrc{atMerge: *inc.PR.MergedAt, before: []prometheus.Sample{alert("A", "pod", "api-0")}, after: []prometheus.Sample{alert("A", "pod", "api-0")}},
	} {
		for _, now := range []time.Time{live.Add(time.Minute), live.Add(10 * time.Minute)} {
			want, err1 := checkRegression(context.Background(), src, inc, now)
			got, err2 := Regression{}.Check(context.Background(), src, inc, now)
			if err1 != nil || err2 != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%+v vs %+v", got, want)
			}
		}
	}
}
