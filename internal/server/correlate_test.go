package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/intake"
)

var corr = Cascade{Hold: true, Correlate: true, Window: 15 * time.Minute, HoldTimeout: 10 * time.Minute}

// One lock, three alerts of web: one diagnosis, the siblings share it (no model call, no cost, marked, no fix of their
// own) and close when their alert clears.
func TestSameWorkloadAlertsShareOneDiagnosis(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Workers: 2, Cascade: corr})
	a := sym("avail", intake.KindAvailabilityBurn, "shop", "web", 0)
	l := sym("lat", intake.KindLatencyBurn, "shop", "web", 30*time.Second)
	x := sym("absent", intake.KindSLIAbsent, "shop", "web", time.Second)
	g.alert.set(a, l, x)
	r := g.once(t)
	if got := g.diag.diagnosed(); len(got) != 1 || got[0] != "avail" {
		t.Fatalf("diagnosed %v, want only the lead", got)
	}
	lead := g.state("avail")
	if lead.State != StateReportOnly || lead.Diagnosis == nil || lead.Diagnosis.Source != "" {
		t.Fatalf("lead %+v", lead)
	}
	for _, id := range []string{"lat", "absent"} {
		sib := g.state(id)
		if sib.State != StateReportOnly || sib.Diagnosis == nil || sib.Diagnosis.Source != "correlated:"+lead.ID ||
			sib.Diagnosis.Conclusion == nil || sib.Diagnosis.Conclusion.Category != lead.Diagnosis.Conclusion.Category ||
			sib.Diagnosis.Fix != nil || sib.Diagnosis.Cost != nil || sib.Cost != nil ||
			sib.Symptom.Annotations[AnnotationCorrelatedWith] != lead.ID || sib.Diagnosis.Symptom != id {
			t.Errorf("%s: %+v", id, sib)
		}
	}
	if len(r.Skipped) != 2 {
		t.Errorf("skipped %v", r.Skipped)
	}
	// another pass changes nothing; when every alert clears, all three close
	g.once(t)
	if len(g.diag.diagnosed()) != 1 {
		t.Fatalf("diagnosed again: %v", g.diag.diagnosed())
	}
	g.alert.set()
	g.once(t)
	for _, id := range []string{"avail", "lat", "absent"} {
		if st := g.state(id).State; st != StateResolved {
			t.Errorf("%s: %s", id, st)
		}
	}
}

// Alerts of different workloads never share, however close they are in time (a caller and its dependency have their own
// evidence); an object-state symptom of the same workload never takes part either.
func TestCorrelationNeverCrossesWorkloadsOrStateSymptoms(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Workers: 2, Cascade: corr})
	g.alert.set(sym("web-avail", intake.KindAvailabilityBurn, "shop", "web", 0),
		sym("api-avail", intake.KindAvailabilityBurn, "shop", "api", time.Second),
		sym("other-ns", intake.KindAvailabilityBurn, "other", "web", 2*time.Second))
	g.once(t)
	got := map[string]bool{}
	for _, id := range g.diag.diagnosed() {
		got[id] = true
	}
	for _, id := range []string{"web-avail", "api-avail", "other-ns"} {
		if !got[id] {
			t.Errorf("%s was not diagnosed on its own: %v", id, g.diag.diagnosed())
		}
		if d := g.state(id).Diagnosis; d != nil && strings.HasPrefix(d.Source, "correlated:") {
			t.Errorf("%s shares a diagnosis", id)
		}
	}
}

// An object-state symptom of the same workload is a root candidate with evidence of its own: it is diagnosed, and the SLO
// alert behind it is held as before, never given the crash's diagnosis.
func TestStateSymptomIsNotCorrelated(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Workers: 2, Cascade: corr})
	g.alert.set(sym("web-avail", intake.KindAvailabilityBurn, "shop", "web", 0), sym("web-crash", intake.KindCrashLoop, "shop", "web", time.Second))
	g.once(t)
	if got := g.diag.diagnosed(); len(got) != 1 || got[0] != "web-crash" {
		t.Fatalf("diagnosed %v", got)
	}
	if d := g.state("web-avail").Diagnosis; d != nil {
		t.Fatalf("the held SLO incident has a diagnosis: %+v", d)
	}
}

// Alerts of one workload further apart than the window are separate faults.
func TestCorrelationWindow(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Workers: 2, Cascade: corr})
	g.alert.set(sym("early", intake.KindAvailabilityBurn, "shop", "web", 0),
		sym("late", intake.KindLatencyBurn, "shop", "web", 20*time.Minute))
	g.once(t)
	if len(g.diag.diagnosed()) != 2 {
		t.Fatalf("diagnosed %v", g.diag.diagnosed())
	}
}

// The lead ends while a sibling's alert still fires: the sibling is diagnosed on its own.
func TestCorrelatedSiblingIsReleasedWhenTheLeadEnds(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Workers: 1, Cascade: corr})
	g.alert.set(sym("avail", intake.KindAvailabilityBurn, "shop", "web", 0), sym("lat", intake.KindLatencyBurn, "shop", "web", time.Second))
	g.once(t)
	lead := g.state("avail")
	lead.State = StateResolved
	g.put(t, lead)
	g.alert.set(sym("lat", intake.KindLatencyBurn, "shop", "web", time.Second))
	g.once(t)
	if got := g.diag.diagnosed(); len(got) != 2 || got[1] != "lat" {
		t.Fatalf("diagnosed %v", got)
	}
	if d := g.state("lat").Diagnosis; d == nil || d.Source != "" {
		t.Fatalf("lat: %+v", d)
	}
}

// Off by configuration: every alert is diagnosed as before.
func TestCorrelationCanBeOff(t *testing.T) {
	c := corr
	c.Correlate = false
	g := newCascadeRig(t, Options{ReportOnly: true, Workers: 2, Cascade: c})
	g.alert.set(sym("a", intake.KindAvailabilityBurn, "shop", "web", 0), sym("b", intake.KindLatencyBurn, "shop", "web", time.Second))
	g.once(t)
	if len(g.diag.diagnosed()) != 2 {
		t.Fatalf("%v", g.diag.diagnosed())
	}
	_ = context.Background
	_ = contract.L0NoFix
}
