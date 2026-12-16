package server

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Today's behaviour, pinned (A5 intake design v0.1 §1 gap 2; step 0: confirm before fixing). These tests document what
// the loop does now; the fix (close a PR-mode report-only incident when its alert clears) comes behind its own switch,
// and these tests change with it.

// noFixDiag: a conclusion that needs a change the platform cannot land (no fix) → the incident ends report-only (a
// report for a human). Counts its calls.
type noFixDiag struct {
	mu sync.Mutex
	n  int
}

func (d *noFixDiag) calls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n
}

func (d *noFixDiag) Diagnose(_ context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	d.mu.Lock()
	d.n++
	d.mu.Unlock()
	return contract.Diagnosis{Schema: contract.SchemaDiagnosis, Symptom: s.ID, By: "ai",
		Conclusion: &contract.Conclusion{Category: "dependency_failure", Layer: contract.L1Config, Confidence: 0.8}}, nil
}

// occurrence: one firing of the same alert (same fingerprint) that started at start.
func occurrence(start time.Duration) contract.Symptom {
	s := sym("web-latency", intake.KindLatencyBurn, "shop", "web", start)
	s.ID = intake.SymptomID(s.Fingerprint, s.StartsAt)
	return s
}

func incidentsOf(t *testing.T, g *cascadeRig, fp string) []port.Incident {
	t.Helper()
	all, err := g.store.ListByState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []port.Incident
	for _, inc := range all {
		if inc.Symptom.Fingerprint == fp {
			out = append(out, inc)
		}
	}
	return out
}

// Gap 2 is real. PR mode: an incident that ended report-only (diagnosed, no landable fix) is NOT closed when its alert
// clears — neither by the complete scanner no longer reporting it nor by Alertmanager's resolved notice. The store
// counts only resolved / rejected as terminal (store.Terminal), so the incident stays "open" for deduplication and
// every later firing of the same alert is dropped by intake without an incident, a diagnosis, a report line or a
// trace entry.
func TestGap2PRModeReportOnlyIncidentNeverClosesAndSwallowsRefire(t *testing.T) {
	g := newCascadeRig(t, Options{})
	d := &noFixDiag{}
	g.s.d.Diagnoser = d
	first := occurrence(0)
	g.alert.set(first)
	g.once(t)
	incs := incidentsOf(t, g, first.Fingerprint)
	if len(incs) != 1 || incs[0].State != StateReportOnly || d.calls() != 1 {
		t.Fatalf("setup: incidents %+v, diagnoses %d: want one report-only incident after one diagnosis", incs, d.calls())
	}

	// the alert clears (the complete scanner no longer reports it): today the incident stays report-only
	g.alert.set()
	g.clock.add(time.Minute)
	g.once(t)
	if got := incidentsOf(t, g, first.Fingerprint); len(got) != 1 || got[0].State != StateReportOnly {
		t.Fatalf("after the alert cleared: %+v; today's behaviour is: still report-only (not closed)", got)
	}

	// Alertmanager's resolved notice for it: no effect either
	resolved := first
	end := g.clock.now()
	resolved.EndsAt = &end
	if err := g.s.Accept(context.Background(), []contract.Symptom{resolved}); err != nil {
		t.Fatal(err)
	}
	g.clock.add(time.Minute)
	g.once(t)
	if got := incidentsOf(t, g, first.Fingerprint); len(got) != 1 || got[0].State != StateReportOnly {
		t.Fatalf("after the resolved notice: %+v; today's behaviour is: still report-only", got)
	}

	// the same alert fires again 30 minutes later (a new occurrence: new start, new symptom id): swallowed
	g.clock.add(30 * time.Minute)
	again := occurrence(g.clock.now().Sub(t0))
	g.alert.set(again)
	r := g.once(t)
	got := incidentsOf(t, g, first.Fingerprint)
	if len(r.Opened) != 0 || len(got) != 1 || got[0].Symptom.ID != first.ID || d.calls() != 1 {
		t.Fatalf("re-fire: opened %v, incidents %d (symptom %s), diagnoses %d; today's behaviour is: nothing opened, "+
			"the old incident still stands for it, no new diagnosis", r.Opened, len(got), got[0].Symptom.ID, d.calls())
	}
	if r.Symptoms != 1 || len(r.Skipped) != 0 || len(r.Held) != 0 || len(r.Errors) != 0 {
		t.Fatalf("re-fire: report %+v; today's behaviour is: the symptom is counted and nothing else says it was dropped", r)
	}
	// and by webhook: the same
	pushed := occurrence(g.clock.now().Sub(t0) + time.Minute)
	if err := g.s.Accept(context.Background(), []contract.Symptom{pushed}); err != nil {
		t.Fatal(err)
	}
	g.clock.add(2 * time.Minute)
	if r := g.once(t); len(r.Opened) != 0 || d.calls() != 1 {
		t.Fatalf("pushed re-fire: opened %v, diagnoses %d; today's behaviour is: swallowed", r.Opened, d.calls())
	}
}

// The contrast that shows gap 2 is PR-mode only: in report-only mode the same incident is closed when its alert clears
// and the next firing opens a new incident with a new diagnosis (design §6.5).
func TestGap2ReportOnlyModeClosesAndReopens(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true})
	d := &noFixDiag{}
	g.s.d.Diagnoser = d
	first := occurrence(0)
	g.alert.set(first)
	g.once(t)
	g.alert.set()
	g.clock.add(time.Minute)
	g.once(t)
	if got := incidentsOf(t, g, first.Fingerprint); len(got) != 1 || got[0].State != StateResolved {
		t.Fatalf("after the alert cleared: %+v, want resolved", got)
	}
	g.clock.add(30 * time.Minute)
	g.alert.set(occurrence(g.clock.now().Sub(t0)))
	r := g.once(t)
	if got := incidentsOf(t, g, first.Fingerprint); len(r.Opened) != 1 || len(got) != 2 || d.calls() != 2 {
		t.Fatalf("re-fire: opened %v, incidents %d, diagnoses %d; want a new incident and a new diagnosis", r.Opened, len(got), d.calls())
	}
}
