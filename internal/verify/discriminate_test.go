package verify

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// cfgSrc: a configuration-value fault. The verify query (restarts == 0) holds before and after the fix; the trigger
// alert is gone after the fix; pods started after the fix went live (podsSince); asked: what was asked and when.
type cfgSrc struct {
	before    float64 // the verify query at detection
	podsSince *float64
	asked     []port.Query
}

func (c *cfgSrc) Name() string { return "prometheus" }
func (c *cfgSrc) Query(_ context.Context, q port.Query) (port.Result, error) {
	c.asked = append(c.asked, q)
	switch {
	case strings.Contains(q.Expr, "ALERTS{"):
		return port.Result{Value: f(0)}, nil
	case strings.Contains(q.Expr, "kube_pod_start_time"):
		return port.Result{Value: c.podsSince}, nil
	case q.At.Before(live):
		return port.Result{Value: f(c.before)}, nil
	}
	return port.Result{Value: f(0)}, nil
}

func cfgIncident() port.Incident {
	l := live
	return port.Incident{
		ID:    "inc-cfg",
		State: StateMerged,
		Symptom: contract.Symptom{Source: "prometheus-alerts", StartsAt: live.Add(-20 * time.Minute),
			Labels: map[string]string{"alertname": "ErrorBudgetBurn", "namespace": "shop", "slo": "order-freshness"},
			Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "worker"}},
		Proposal: &contract.Proposal{ID: "p", Category: "runtime_config_value", Where: "runtime_config", Layer: contract.L1Config,
			Diagnosis: contract.DiagnosisRef{By: "ai"}, Change: contract.FixSpec{Plugin: "gitops", Op: "revert-change"},
			Verify: &contract.VerifySpec{Source: "prometheus", Expect: "== 0", Within: "30m", Hold: "2m",
				Query: `sum(increase(kube_pod_container_status_restarts_total{namespace="shop",pod=~"worker-.*"}[3m]))`}},
		PR:     &port.PR{ID: "1", State: "merged"},
		LiveAt: &l,
	}
}

func resolve(t *testing.T, v *Verifier, c *clock, inc port.Incident) *contract.Outcome {
	t.Helper()
	d, err := v.Check(context.Background(), inc)
	if err != nil {
		t.Fatal(err)
	}
	c.add(3 * time.Minute)
	d, err = v.Check(context.Background(), d.Incident)
	if err != nil || d.Outcome == nil || d.Outcome.State != contract.OutcomeResolved {
		t.Fatalf("want resolved: %v %+v", err, d.Outcome)
	}
	return d.Outcome
}

func cfgVerifier(src *cfgSrc, discriminating, cure bool) (*Verifier, *clock) {
	c := &clock{t: live.Add(time.Minute)}
	return &Verifier{Sources: reg{"prometheus": src}, Hold: NewMemHold(), Now: c.now, Trigger: true,
		Discriminating: discriminating, Cure: cure}, c
}

// Off: the outcome is what it was (no query before the fix, no cure, symptom counted).
func TestDiscriminatingAndCureOffUnchanged(t *testing.T) {
	src := &cfgSrc{before: 0, podsSince: f(1)}
	v, c := cfgVerifier(src, false, false)
	o := resolve(t, v, c, cfgIncident())
	if !reflect.DeepEqual(o.Verified, []string{contract.VerifiedSymptom, contract.VerifiedTrigger}) || o.Cure != "" || strings.Contains(o.Note, "检测时") {
		t.Errorf("off: %+v", o)
	}
	for _, q := range src.asked {
		if q.Name == "verify-baseline" || q.Name == "verify-cure" {
			t.Errorf("off asked %s", q.Name)
		}
	}
}

func TestDiscriminating(t *testing.T) {
	// the query held at detection: not evidence
	src := &cfgSrc{before: 0}
	v, c := cfgVerifier(src, true, false)
	o := resolve(t, v, c, cfgIncident())
	if !reflect.DeepEqual(o.Verified, []string{contract.VerifiedTrigger}) || !strings.Contains(o.Note, "检测时") {
		t.Errorf("held at detection: %+v", o)
	}
	var at time.Time
	for _, q := range src.asked {
		if q.Name == "verify-baseline" {
			at = q.At
		}
	}
	if !at.Equal(live.Add(-20 * time.Minute)) {
		t.Errorf("baseline asked at %v", at)
	}
	// the query did not hold at detection (3 restarts): evidence, as before
	src = &cfgSrc{before: 3}
	v, c = cfgVerifier(src, true, false)
	if o := resolve(t, v, c, cfgIncident()); !reflect.DeepEqual(o.Verified, []string{contract.VerifiedSymptom, contract.VerifiedTrigger}) || strings.Contains(o.Note, "检测时") {
		t.Errorf("discriminating query: %+v", o)
	}
	// the diagnosis's evaluation time is preferred over the symptom start
	inc := cfgIncident()
	inc.Symptom.Annotations = map[string]string{contract.AnnotationEvalAt: live.Add(-5 * time.Minute).Format(time.RFC3339)}
	if got := detectedAt(inc); !got.Equal(live.Add(-5 * time.Minute)) {
		t.Errorf("detectedAt %v", got)
	}
	inc.Symptom.Annotations, inc.Symptom.StartsAt = nil, live.Add(time.Minute) // after the fix: not known
	if !detectedAt(inc).IsZero() {
		t.Error("a time after the fix is no baseline")
	}
}

func TestCure(t *testing.T) {
	// pods started after the fix, no cause check: rollout
	v, c := cfgVerifier(&cfgSrc{podsSince: f(1)}, false, true)
	if o := resolve(t, v, c, cfgIncident()); o.Cure != contract.CureRollout {
		t.Errorf("rollout: %+v", o)
	}
	// no pod started after the fix: no claim
	v, c = cfgVerifier(&cfgSrc{podsSince: f(0)}, false, true)
	if o := resolve(t, v, c, cfgIncident()); o.Cure != "" {
		t.Errorf("no rollout: %+v", o)
	}
	// the query has no data: a gitops fix of a workload is taken as a rollout
	v, c = cfgVerifier(&cfgSrc{}, false, true)
	if o := resolve(t, v, c, cfgIncident()); o.Cure != contract.CureRollout {
		t.Errorf("unknown, gitops: %+v", o)
	}
	// a cause check held: cause_removed
	inc := cfgIncident()
	inc.Proposal.Verify.Cause = &contract.VerifyCheck{Source: "prometheus", Query: "cause", Expect: "== 0"}
	v, c = cfgVerifier(&cfgSrc{podsSince: f(1)}, false, true)
	if o := resolve(t, v, c, inc); o.Cure != contract.CureCauseRemoved {
		t.Errorf("cause: %+v", o)
	}
	if q := RolloutQuery("shop", "worker", live); !strings.Contains(q, `kube_pod_start_time{namespace="shop"`) || !strings.Contains(q, ">= 1797379140") {
		t.Errorf("query %s", q)
	}
}
