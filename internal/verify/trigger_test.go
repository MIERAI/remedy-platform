package verify

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// alertSrc: the verify query holds (0.08), the ALERTS query answers alert.
type alertSrc struct{ alert float64 }

func (a *alertSrc) Name() string { return "prometheus" }
func (a *alertSrc) Query(_ context.Context, q port.Query) (port.Result, error) {
	if strings.Contains(q.Expr, "ALERTS{") {
		return port.Result{Value: f(a.alert)}, nil
	}
	return port.Result{Value: f(0.08)}, nil
}

func TestTriggerStillFiringIsNotEffective(t *testing.T) {
	src := &alertSrc{alert: 1}
	c := &clock{t: live.Add(time.Minute)}
	v := &Verifier{Sources: reg{"prometheus": src}, Hold: NewMemHold(), Now: c.now, Trigger: true}
	inc := incident()
	inc.Symptom.Source = "prometheus-alerts"
	inc.Symptom.Target.Name = "api"
	inc.Symptom.Labels = map[string]string{"alertname": "CPUThrottlingHigh", "namespace": "shop", "pod": "api-7f-x"}
	if q := TriggerQuery(inc.Symptom); q != `max(ALERTS{alertname="CPUThrottlingHigh",alertstate="firing",namespace="shop",pod=~"api-.*"}) or vector(0)` {
		t.Fatal(q)
	}
	d, _ := v.Check(context.Background(), inc)
	inc = d.Incident
	c.add(2 * time.Hour)
	if d, _ = v.Check(context.Background(), inc); d.Outcome != nil {
		t.Fatal("resolved while the trigger fires")
	}
	c.add(7 * 24 * time.Hour)
	d, _ = v.Check(context.Background(), d.Incident)
	if d.Outcome == nil || d.Outcome.State != contract.OutcomeNotEffective || !strings.Contains(d.Outcome.Note, "还在响") {
		t.Fatalf("%+v", d.Outcome)
	}
	// trigger gone: resolved after the hold
	src.alert = 0
	c = &clock{t: live.Add(time.Minute)}
	v = &Verifier{Sources: reg{"prometheus": src}, Hold: NewMemHold(), Now: c.now, Trigger: true}
	d, _ = v.Check(context.Background(), inc)
	c.add(61 * time.Minute)
	if d, _ = v.Check(context.Background(), d.Incident); d.Outcome == nil || d.Outcome.State != contract.OutcomeResolved {
		t.Fatalf("%+v", d.Outcome)
	}
}
