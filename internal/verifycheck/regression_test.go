package verifycheck

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/verify"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// nsSrc: the fix's verify query holds; ALERTS differ before and after the merge; restarts before the merge.
type nsSrc struct {
	before, after  []prometheus.Sample
	restartsBefore float64
}

func (s *nsSrc) Name() string { return "prometheus" }
func (s *nsSrc) Query(_ context.Context, q port.Query) (port.Result, error) {
	switch {
	case strings.Contains(q.Expr, "restarts_total"):
		if q.At.Before(live) {
			return port.Result{Value: f(s.restartsBefore)}, nil
		}
		return port.Result{Value: f(0)}, nil
	case strings.HasPrefix(q.Expr, "max(ALERTS{"):
		return port.Result{Value: f(0)}, nil
	}
	return port.Result{Value: f(0.05)}, nil
}
func (s *nsSrc) Vector(_ context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	if !strings.HasPrefix(expr, "ALERTS{") && !strings.HasPrefix(expr, "max_over_time(ALERTS{") {
		return nil, nil
	}
	if at.Before(live) {
		return s.before, nil
	}
	return s.after, nil
}

func alert(name string, l ...string) prometheus.Sample {
	m := map[string]string{"alertname": name}
	for i := 0; i+1 < len(l); i += 2 {
		m[l[i]] = l[i+1]
	}
	return prometheus.Sample{Labels: m, Value: 1}
}

// A fix makes another workload of the namespace fail (or an SLO burn): regressed, not resolved.
func TestRegressionWatch(t *testing.T) {
	src := &nsSrc{before: []prometheus.Sample{alert("CPUThrottlingHigh", "pod", "worker-55f8776f8-59xf2")},
		after: []prometheus.Sample{alert("KubePodCrashLooping", "pod", "api-7d9f8c6b5d-x2k4p"), alert("ErrorBudgetBurn", "slo", "shop-api-availability")}}
	c := &clock{t: live.Add(30 * time.Second)}
	v := &verify.Verifier{Sources: reg{"prometheus": src}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Regression: Regression{}}
	d := runUntilDecided(t, v, c, cpuFixOnCrashingWorkload(), 30*time.Second, 40)
	if d.Outcome.State != contract.OutcomeRegressed || d.Incident.State != verify.StateDiagnosing || len(d.Incident.PreviousFixes) != 1 {
		t.Fatalf("%s %s: %s", d.Outcome.State, d.Incident.State, d.Outcome.Note)
	}
	if !strings.Contains(d.Outcome.Note, "KubePodCrashLooping/api") || !strings.Contains(d.Outcome.Note, "ErrorBudgetBurn/shop-api-availability") ||
		d.Regression == nil || d.Regression.Before != 1 {
		t.Fatalf("%s %+v", d.Outcome.Note, d.Regression)
	}
}

// The fix's own workload was already unhealthy before the merge: its alerts that fire only now are the fault the fix
// missed (health / partial), not a regression; nothing new elsewhere → resolved.
func TestRegressionWatchIgnoresPreexistingOwnSymptoms(t *testing.T) {
	src := &nsSrc{restartsBefore: 4, after: []prometheus.Sample{alert("KubePodCrashLooping", "pod", "worker-57f4d47496-7n7qh")}}
	c := &clock{t: live.Add(30 * time.Second)}
	v := &verify.Verifier{Sources: reg{"prometheus": src}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Regression: Regression{}}
	d := runUntilDecided(t, v, c, cpuFixOnCrashingWorkload(), 30*time.Second, 40)
	if d.Outcome.State == contract.OutcomeRegressed {
		t.Fatalf("pre-existing symptom of the own workload counted as a regression: %s", d.Outcome.Note)
	}
	// the same with health on: partial (the crash loop is the fault the CPU fix missed)
	src2 := &healthSrc{restarts: 3, alerts: []prometheus.Sample{{Labels: map[string]string{"alertname": "KubePodCrashLooping"}, Value: 1}}}
	c = &clock{t: live.Add(30 * time.Second)}
	v = &verify.Verifier{Sources: reg{"prometheus": src2}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Regression: Regression{}, Health: &Health{}}
	if d = runUntilDecided(t, v, c, cpuFixOnCrashingWorkload(), 30*time.Second, 40); d.Outcome.State != contract.OutcomeMitigated {
		t.Fatalf("%s: %s", d.Outcome.State, d.Outcome.Note)
	}
	// a transient new alert (shorter than hold) does not regress
	src3 := &nsSrc{after: []prometheus.Sample{alert("KubePodNotReady", "pod", "api-7d9f8c6b5d-x2k4p")}}
	c = &clock{t: live.Add(30 * time.Second)}
	v = &verify.Verifier{Sources: reg{"prometheus": src3}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Regression: Regression{}}
	inc := cpuFixOnCrashingWorkload()
	d, _ = v.Check(context.Background(), inc)
	src3.after = nil
	c.add(30 * time.Second)
	if d = runUntilDecided(t, v, c, d.Incident, 30*time.Second, 40); d.Outcome.State != contract.OutcomeResolved {
		t.Fatalf("%s: %s", d.Outcome.State, d.Outcome.Note)
	}
}

// A consequence of the original fault that was already pending before the merge and fires only after it (an SLO burn
// reaching its for:) is no regression: the before-set is every alert pending or firing since the symptom started.
func TestRegressionWatchCountsPendingBeforeMerge(t *testing.T) {
	src := &nsSrc{before: []prometheus.Sample{alert("ErrorBudgetBurn", "slo", "web-availability", "alertstate", "pending")},
		after: []prometheus.Sample{alert("ErrorBudgetBurn", "slo", "web-availability", "alertstate", "firing")}}
	c := &clock{t: live.Add(30 * time.Second)}
	v := &verify.Verifier{Sources: reg{"prometheus": src}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Regression: Regression{}}
	inc := cpuFixOnCrashingWorkload()
	inc.Symptom.StartsAt = live.Add(-6 * time.Minute)
	if d := runUntilDecided(t, v, c, inc, 30*time.Second, 40); d.Outcome.State == contract.OutcomeRegressed {
		t.Fatalf("pending-before alert counted: %s", d.Outcome.Note)
	}
	if q := beforeQuery("shop", 11*time.Minute); !strings.Contains(q, `alertstate=~"firing|pending"`) || !strings.Contains(q, "[660s]") {
		t.Fatal(q)
	}
}

// Several fixes went live in the namespace (zoo 12-03 traffic-spike: a memory fix on web and three scale-outs within
// minutes, the spike's SLO burns firing): the new alerts are not attributed to one fix — no regression, no revert.
func TestRegressionWatchNeedsASingleWriter(t *testing.T) {
	src := &nsSrc{after: []prometheus.Sample{alert("ErrorBudgetBurn", "slo", "web-latency")}}
	c := &clock{t: live.Add(30 * time.Second)}
	v := &verify.Verifier{Sources: reg{"prometheus": src}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Regression: Regression{},
		Concurrent: func(context.Context, port.Incident, time.Time, time.Time) ([]string, error) {
			return []string{"inc-b"}, nil
		}}
	d := runUntilDecided(t, v, c, cpuFixOnCrashingWorkload(), 30*time.Second, 40)
	if d.Outcome.State == contract.OutcomeRegressed || d.Regression == nil || len(d.Regression.Concurrent) != 1 {
		t.Fatalf("%s: %s %+v", d.Outcome.State, d.Outcome.Note, d.Regression)
	}
}

func TestWorkloadOfPod(t *testing.T) {
	for pod, want := range map[string]string{"api-7d9f8c6b5d-x2k4p": "api", "postgres-0": "postgres", "node-exporter-x2k4p": "node-exporter", "standalone": "standalone"} {
		if got := workloadOfPod(pod); got != want {
			t.Errorf("%s → %s, want %s", pod, got, want)
		}
	}
}
