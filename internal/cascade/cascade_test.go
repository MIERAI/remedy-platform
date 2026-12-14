package cascade

import (
	"context"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// reader: an in-memory store, read only.
type reader []port.Incident

func (r reader) GetIncident(_ context.Context, id string) (*port.Incident, error) {
	for _, inc := range r {
		if inc.ID == id {
			return &inc, nil
		}
	}
	return nil, nil
}

func (r reader) ListByState(_ context.Context, states ...string) ([]port.Incident, error) {
	var out []port.Incident
	for _, inc := range r {
		for _, s := range states {
			if inc.State == s {
				out = append(out, inc)
				break
			}
		}
	}
	return out, nil
}

var t0 = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

func inc(id, kind, name string, start time.Duration) port.Incident {
	return port.Incident{ID: id, State: admission.StateOpen, CreatedAt: t0.Add(start), Symptom: contract.Symptom{ID: id, Fingerprint: id,
		Kind: kind, Source: "prometheus-alerts", StartsAt: t0.Add(start), Target: contract.Target{Namespace: "shop", Name: name}}}
}

// The policy alone (no loop, no store writes): root-first order, a hold that annotates, a cleared alert closed, an
// unsettled one waiting, a sibling correlated with its diagnosed lead, and its release when the lead ends.
func TestPolicy(t *testing.T) {
	ctx := context.Background()
	lead := inc("lead", intake.KindLatencyBurn, "web", 0)
	lead.State = admission.StateReportOnly
	lead.Diagnosis = &contract.Diagnosis{ID: "d", Conclusion: &contract.Conclusion{Cause: "lock"}}
	todo := []port.Incident{
		inc("slo", intake.KindAvailabilityBurn, "api", time.Minute),
		inc("crash", intake.KindCrashLoop, "db", 2*time.Minute),
		inc("sib", intake.KindAvailabilityBurn, "web", time.Minute),
		inc("cleared", intake.KindLatencyBurn, "cart", time.Minute),
		inc("fresh", intake.KindCrashLoop, "cache", 9*time.Minute),
	}
	st := reader(append(append([]port.Incident(nil), todo...), lead))
	p := &Policy{Cascade: Options{Hold: true, Correlate: true, Window: 15 * time.Minute, HoldTimeout: 10 * time.Minute}, Settle: 2 * time.Minute, ReportOnly: true}
	active := map[string]bool{"slo": true, "crash": true, "sib": true, "fresh": true}
	ds, err := p.Admit(ctx, st, admission.Input{Todo: todo, Scan: admission.Scan{Active: active, Complete: true}, Now: t0.Add(10 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]admission.Decision{}
	var order []string
	for _, d := range ds {
		got[d.Incident.ID] = d
		order = append(order, d.Incident.ID)
	}
	if order[0] != "crash" || order[1] != "fresh" {
		t.Errorf("order %v: roots first", order)
	}
	if d := got["slo"]; d.Action != admission.Hold || d.By != "crash" || !d.Changed || d.Incident.Symptom.Annotations[admission.AnnotationHeldBy] != "crash" {
		t.Errorf("slo: %+v", d)
	}
	if d := got["cleared"]; d.Action != admission.Close || d.Outcome != "" || d.Incident.State != admission.StateResolved {
		t.Errorf("cleared: %+v", d)
	}
	if d := got["fresh"]; d.Action != admission.Wait {
		t.Errorf("fresh (not settled): %+v", d)
	}
	if d := got["crash"]; d.Action != admission.Diagnose {
		t.Errorf("crash: %+v", d)
	}
	sib := got["sib"]
	if sib.Action != admission.Close || sib.Outcome != contract.OutcomeReportOnly || !admission.Correlated(sib.Incident) ||
		sib.Incident.Symptom.Annotations[AnnotationCorrelatedWith] != "lead" {
		t.Fatalf("sib: %+v", sib)
	}
	// the lead ends while the sibling's alert fires: released
	lead.State = admission.StateResolved
	rel, err := p.Release(ctx, reader{lead, sib.Incident}, admission.Input{Scan: admission.Scan{Active: active, Complete: true}, Now: t0.Add(20 * time.Minute)})
	if err != nil || len(rel) != 1 || rel[0].State != admission.StateOpen || rel[0].Diagnosis != nil {
		t.Fatalf("release: %+v %v", rel, err)
	}
}
