package verifycheck

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/verify"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// healthSrc: the CPU verify query holds and the trigger is gone; the workload's other facts are configurable.
type healthSrc struct {
	restarts, oom float64
	waiting       []prometheus.Sample
	alerts        []prometheus.Sample
	asked         []string
}

func (h *healthSrc) Name() string { return "prometheus" }
func (h *healthSrc) Query(_ context.Context, q port.Query) (port.Result, error) {
	h.asked = append(h.asked, q.Expr)
	switch {
	case strings.Contains(q.Expr, "kube_pod_container_status_restarts_total"):
		return port.Result{Value: f(h.restarts)}, nil
	case strings.Contains(q.Expr, `reason="OOMKilled"`):
		return port.Result{Value: f(h.oom)}, nil
	case strings.HasPrefix(q.Expr, "max(ALERTS{"): // trigger
		return port.Result{Value: f(0)}, nil
	}
	return port.Result{Value: f(0.05)}, nil // the verify query: throttling 5%
}
func (h *healthSrc) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	h.asked = append(h.asked, expr)
	if strings.Contains(expr, "waiting_reason") {
		return h.waiting, nil
	}
	return h.alerts, nil
}

// cpuFixOnCrashingWorkload: the zoo's 12-03 run-1: CPUThrottlingHigh fired first, a CPU limit was raised, the alert
// cleared — while the same container crash-looped on a 4Mi memory limit.
func cpuFixOnCrashingWorkload() port.Incident {
	inc := incident()
	inc.Symptom = contract.Symptom{Kind: "cpu-throttling", Source: "prometheus-alerts",
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "worker"},
		Labels: map[string]string{"alertname": "CPUThrottlingHigh", "namespace": "shop", "pod": "worker-55f8776f8-59xf2"}}
	inc.Proposal = &contract.Proposal{ID: "cpu_saturation/worker/09", Category: "cpu_saturation", Layer: contract.L1Config,
		Diagnosis: contract.DiagnosisRef{By: "ai", Model: "m"},
		Change:    contract.FixSpec{Plugin: "gitops", Op: "set-resources"},
		Verify:    &contract.VerifySpec{Source: "prometheus", Query: "throttled_share", Expect: "< 0.25", Within: "12m", Hold: "2m"}}
	return inc
}

func TestColocatedSymptomMakesFixPartial(t *testing.T) {
	src := &healthSrc{restarts: 3, oom: 1, waiting: []prometheus.Sample{{Labels: map[string]string{"reason": "CrashLoopBackOff"}, Value: 1}}}
	c := &clock{t: live.Add(30 * time.Second)}
	v := &verify.Verifier{Sources: reg{"prometheus": src}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Health: &Health{}}
	d := runUntilDecided(t, v, c, cpuFixOnCrashingWorkload(), 30*time.Second, 40)
	if d.Outcome.State != contract.OutcomeMitigated || d.Incident.State != verify.StateDiagnosing {
		t.Fatalf("outcome %s, incident %s: %s", d.Outcome.State, d.Incident.State, d.Outcome.Note)
	}
	for _, want := range []string{"部分修好", "重启 3 次", "OOMKilled", "CrashLoopBackOff"} {
		if !strings.Contains(d.Outcome.Note, want) {
			t.Errorf("note lacks %q: %s", want, d.Outcome.Note)
		}
	}
	// the re-diagnosis sees what was observed; the fix counts as an attempt
	if len(d.Incident.PreviousFixes) != 1 || len(d.Incident.Tried) != 1 || !strings.Contains(d.Incident.Tried[0].Note, "CrashLoopBackOff") {
		t.Fatalf("tried %+v", d.Incident.Tried)
	}
	if !c.t.Before(live.Add(12 * time.Minute)) {
		t.Fatalf("decided only at %v: should not wait for the deadline", c.t)
	}
	// the restart window starts when the fix went live (restarts before it are what the fix fixed)
	re := regexp.MustCompile(`\[(\d+)s\]`)
	for _, q := range src.asked {
		if m := re.FindStringSubmatch(q); m != nil && strings.Contains(q, "restarts") {
			if n, _ := strconv.Atoi(m[1]); n < 60 || n > 300 {
				t.Fatalf("restart window %ds: %s", n, q)
			}
		}
	}
}

func TestHealthyWorkloadResolves(t *testing.T) {
	src := &healthSrc{oom: 1} // an old OOMKilled termination alone is no symptom
	c := &clock{t: live.Add(30 * time.Second)}
	v := &verify.Verifier{Sources: reg{"prometheus": src}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Health: &Health{}}
	d := runUntilDecided(t, v, c, cpuFixOnCrashingWorkload(), 30*time.Second, 40)
	if d.Outcome.State != contract.OutcomeResolved {
		t.Fatalf("%s: %s", d.Outcome.State, d.Outcome.Note)
	}
}

func TestOtherAlertOfWorkloadBlocksResolved(t *testing.T) {
	src := &healthSrc{alerts: []prometheus.Sample{{Labels: map[string]string{"alertname": "KubePodCrashLooping"}, Value: 1}}}
	c := &clock{t: live.Add(30 * time.Second)}
	v := &verify.Verifier{Sources: reg{"prometheus": src}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Health: &Health{}}
	d := runUntilDecided(t, v, c, cpuFixOnCrashingWorkload(), 30*time.Second, 40)
	if d.Outcome.State != contract.OutcomeMitigated || !strings.Contains(d.Outcome.Note, "KubePodCrashLooping") {
		t.Fatalf("%s: %s", d.Outcome.State, d.Outcome.Note)
	}
	q := HealthQueries("shop", "worker", "300s", "CPUThrottlingHigh")["alerts"]
	if !strings.Contains(q, `alertname!="CPUThrottlingHigh"`) || !strings.Contains(q, `deployment="worker"`) {
		t.Fatal(q)
	}
}

// A transient co-located symptom (one restart during the rollout) does not make the fix partial: it only delays
// resolved until the workload has been healthy for the hold window.
func TestTransientRestartOnlyDelays(t *testing.T) {
	src := &healthSrc{restarts: 1}
	c := &clock{t: live.Add(30 * time.Second)}
	v := &verify.Verifier{Sources: reg{"prometheus": src}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Health: &Health{}}
	inc := cpuFixOnCrashingWorkload()
	d, _ := v.Check(context.Background(), inc)
	inc = d.Incident
	c.add(time.Minute)
	src.restarts = 0
	d = runUntilDecided(t, v, c, inc, 30*time.Second, 40)
	if d.Outcome.State != contract.OutcomeResolved {
		t.Fatalf("%s: %s", d.Outcome.State, d.Outcome.Note)
	}
}

func TestHealthSkipsMitigationsAndNonWorkloads(t *testing.T) {
	// mitigations are skipped by the verifier (verify's TestHealthSkipsMitigations)
	src := &healthSrc{restarts: 5}
	inc := cpuFixOnCrashingWorkload()
	inc.Symptom.Target = contract.Target{Kind: "site", Name: "x"}
	if r, _ := (&Health{}).Check(context.Background(), src, inc, live); r.Checked || !r.OK {
		t.Fatalf("%+v", r)
	}
	if !regexp.MustCompile(`^(?:`+verify.PodRegex("api")+`)$`).MatchString("api-7f9c8d6b5-x2k4p") ||
		regexp.MustCompile(`^(?:`+verify.PodRegex("api")+`)$`).MatchString("api-gateway-7f9c8d6b5-x2k4p") ||
		!regexp.MustCompile(`^(?:`+verify.PodRegex("postgres")+`)$`).MatchString("postgres-0") {
		t.Fatal("pod regex")
	}
}

// The zoo's verifier sanity: before the fix (restarts, crash loop) the resolved conditions fail even though the
// symptom query (CPU throttling) already holds — a symptom-only check could not tell; after, they hold.
func TestConditionsAt(t *testing.T) {
	src := &healthSrc{restarts: 3, waiting: []prometheus.Sample{{Labels: map[string]string{"reason": "CrashLoopBackOff"}, Value: 1}}}
	v := &verify.Verifier{Sources: reg{"prometheus": src}, Trigger: true, Health: &Health{}}
	inc := cpuFixOnCrashingWorkload()
	c, err := v.ConditionsAt(context.Background(), inc, live.Add(-30*time.Second))
	if err != nil || !c.Symptom || !c.Trigger || c.Health || c.All() {
		t.Fatalf("%+v %v", c, err)
	}
	src.restarts, src.waiting = 0, nil
	if c, _ = v.ConditionsAt(context.Background(), inc, live.Add(5*time.Minute)); !c.All() {
		t.Fatalf("%+v", c)
	}
}
