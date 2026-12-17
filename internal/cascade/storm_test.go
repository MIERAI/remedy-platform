package cascade

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
)

func ended(id, fp string, end time.Duration, o *contract.Outcome) port.Incident {
	e := inc(id, intake.KindPodNotReady, "edge", 0)
	e.Symptom.Fingerprint, e.State, e.UpdatedAt, e.Outcome = fp, admission.StateResolved, t0.Add(end), o
	e.Diagnosis = &contract.Diagnosis{ID: "d-" + id, Source: "ai", Conclusion: &contract.Conclusion{Category: "transient", Layer: contract.L0NoFix},
		Fix: &contract.FixSpec{Plugin: "gitops", Op: "x"}}
	return e
}

// Re-flap merge: a re-fire within the window of an ended incident with a diagnosis and no fix borrows it (no fix, report
// only, the source correlated:<previous>, annotated); the latest ended incident is the one borrowed from; never after the
// window, never from an incident a fix ended (outcome resolved, a PR, a tried fix) or a parked one, never when off; a
// re-flap is not released when its previous incident is gone.
func TestReflap(t *testing.T) {
	ctx := context.Background()
	noFix := &contract.Outcome{State: contract.OutcomeNoFix}
	p := &Policy{Reflap: 15 * time.Minute}
	refire := func(fp string, at time.Duration) port.Incident {
		r := inc("re-"+fp, intake.KindPodNotReady, "edge", at)
		r.Symptom.Fingerprint = fp
		return r
	}
	fixed := ended("fixed", "f-fixed", 10*time.Minute, &contract.Outcome{State: contract.OutcomeResolved})
	pr := ended("pr", "f-pr", 10*time.Minute, noFix)
	pr.PR = &port.PR{URL: "u"}
	tried := ended("tried", "f-tried", 10*time.Minute, noFix)
	tried.PreviousFixes = []string{"p"}
	parked := ended("parked", "f-parked", 10*time.Minute, noFix)
	parked.Symptom.Annotations = map[string]string{admission.AnnotationDeadLetter: "diagnose:error"}
	st := reader{ended("old", "f-ok", 2*time.Minute, noFix), ended("new", "f-ok", 9*time.Minute, noFix),
		ended("late", "f-late", 0, noFix), fixed, pr, tried, parked}
	todo := []port.Incident{refire("f-ok", 20*time.Minute), refire("f-late", 20*time.Minute), refire("f-fixed", 20*time.Minute),
		refire("f-pr", 20*time.Minute), refire("f-tried", 20*time.Minute), refire("f-parked", 20*time.Minute)}
	ds, err := p.Admit(ctx, st, admission.Input{Todo: todo, Now: t0.Add(20 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		id := d.Incident.ID
		if id != "re-f-ok" {
			if d.Action != admission.Diagnose {
				t.Errorf("%s: %+v, want diagnosed", id, d)
			}
			continue
		}
		dx := d.Incident.Diagnosis
		if d.Action != admission.Close || d.Outcome != contract.OutcomeReportOnly || d.Incident.State != admission.StateReportOnly ||
			dx == nil || dx.Source != admission.SourceCorrelated+"new" || dx.Fix != nil || !dx.ReportOnly ||
			d.Incident.Symptom.Annotations[AnnotationReflapOf] != "new" || !admission.Correlated(d.Incident) {
			t.Fatalf("re-flap: %+v %+v", d, dx)
		}
		// the previous incident is gone / resolved: a re-flap is not released (a correlated sibling would be)
		rel, err := p.Release(ctx, reader{d.Incident}, admission.Input{Scan: admission.Scan{Active: map[string]bool{"f-ok": true}, Complete: true}, Now: t0.Add(30 * time.Minute)})
		if err != nil || len(rel) != 0 {
			t.Errorf("re-flap released: %+v %v", rel, err)
		}
	}
	off, err := (&Policy{}).Admit(ctx, st, admission.Input{Todo: todo[:1], Now: t0.Add(20 * time.Minute)})
	if err != nil || off[0].Action != admission.Diagnose {
		t.Errorf("off: %+v %v", off, err)
	}
}

func incs(prefix string, n int, at time.Duration, state string) []port.Incident {
	var out []port.Incident
	for i := range n {
		x := inc(fmt.Sprintf("%s%02d", prefix, i), intake.KindCrashLoop, fmt.Sprintf("%s%02d", prefix, i), at)
		x.Symptom.Target.Namespace = "ns-" + prefix + fmt.Sprint(i) // no holds between them
		x.State = state
		out = append(out, x)
	}
	return out
}

func actions(ds []admission.Decision) (diag []string, wait int) {
	for _, d := range ds {
		switch d.Action {
		case admission.Diagnose:
			diag = append(diag, d.Incident.ID)
		case admission.Wait:
			wait++
		}
	}
	return diag, wait
}

// The storm: below the threshold nothing changes; at it the storm starts, new incidents wait out the collect, at most
// MaxPerRound are admitted per round, first tries before retries; it ends after Quiet below half the threshold, with a
// summary line; metrics; Current.
func TestStorm(t *testing.T) {
	ctx := context.Background()
	s := NewStorm(StormOptions{Threshold: 6, Window: 2 * time.Minute, Collect: 30 * time.Second, MaxPerRound: 3, Quiet: 5 * time.Minute})
	p := &Policy{Storm: s}
	admit := func(todo []port.Incident, now time.Duration) []admission.Decision {
		t.Helper()
		ds, err := p.Admit(ctx, reader(todo), admission.Input{Todo: todo, Now: t0.Add(now)})
		if err != nil {
			t.Fatal(err)
		}
		return ds
	}
	// 5 opened: no storm, all diagnosed
	first := incs("a", 5, 0, admission.StateOpen)
	if diag, wait := actions(admit(first, 0)); len(diag) != 5 || wait != 0 {
		t.Fatalf("below the threshold: diagnose %v, wait %d", diag, wait)
	}
	if _, on := s.Current(); on {
		t.Fatal("storm below the threshold")
	}
	// 4 retries (still diagnosing) + 5 new: 10 within the window → storm; the new ones wait out the collect, the
	// retries (old enough) take the places: 3 of 4
	retries := incs("a", 4, 0, admission.StateDiagnosing)
	fresh := incs("b", 5, 20*time.Second, admission.StateOpen)
	diag, wait := actions(admit(append(append([]port.Incident(nil), retries...), fresh...), 30*time.Second))
	if len(diag) != 3 || wait != 6 {
		t.Fatalf("storm start: diagnose %v, wait %d; want 3 retries, 6 waiting", diag, wait)
	}
	c, on := s.Current()
	if !on || c.Incidents != 10 || c.Waiting != 6 {
		t.Fatalf("current %+v %v", c, on)
	}
	// after the collect the first tries go ahead of the retries, 3 a round
	ds := admit(append(append([]port.Incident(nil), retries...), fresh...), 60*time.Second)
	diag, wait = actions(ds)
	if len(diag) != 3 || wait != 6 || !strings.HasPrefix(diag[0], "b") || !strings.HasPrefix(diag[2], "b") {
		t.Fatalf("after collect: diagnose %v, wait %d; want 3 first tries", diag, wait)
	}
	if ds[0].Action != admission.Diagnose || ds[2].Action != admission.Diagnose {
		t.Errorf("the round's diagnoses not first: %+v", ds)
	}
	// quiet: nothing new; the storm stays until Quiet below half, then ends with a summary
	admit(nil, 3*time.Minute) // 0 within the window: calm from here
	if _, on := s.Current(); !on {
		t.Fatal("ended before Quiet")
	}
	if diag, wait := actions(admit(fresh, 8*time.Minute)); len(diag) != 5 || wait != 0 {
		t.Fatalf("after the storm: diagnose %v, wait %d", diag, wait)
	}
	lines := s.Lines()
	if len(lines) != 1 || !strings.Contains(lines[0], "10") {
		t.Errorf("lines %q", lines)
	}
	var m strings.Builder
	if err := s.WriteMetrics(&m); err != nil || !strings.Contains(m.String(), "remedy_intake_storm 0\n") || !strings.Contains(m.String(), "remedy_intake_storms_total 1\n") {
		t.Errorf("metrics %q %v", m.String(), err)
	}
	var nilStorm *Storm
	if nilStorm.Lines() != nil || nilStorm.WriteMetrics(&m) != nil {
		t.Error("nil storm")
	}
}

// The storm never delays a hold, a close or a correlation: only diagnoses wait.
func TestStormOnlyDiagnosesWait(t *testing.T) {
	ctx := context.Background()
	s := NewStorm(StormOptions{Threshold: 2})
	p := &Policy{Storm: s, Cascade: Options{Hold: true, Window: 15 * time.Minute, HoldTimeout: 10 * time.Minute}}
	root := inc("root", intake.KindCrashLoop, "db", 0)
	slo := inc("slo", intake.KindLatencyBurn, "web", 0)
	gone := inc("gone", intake.KindLatencyBurn, "cart", 0)
	todo := []port.Incident{root, slo, gone}
	ds, err := p.Admit(ctx, reader(todo), admission.Input{Todo: todo, Scan: admission.Scan{Active: map[string]bool{"root": true, "slo": true}, Complete: true}, Now: t0.Add(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]admission.Action{}
	for _, d := range ds {
		got[d.Incident.ID] = d.Action
	}
	if got["root"] != admission.Wait || got["slo"] != admission.Hold || got["gone"] != admission.Close {
		t.Errorf("decisions %v", got)
	}
}

// The inbox merge: a firing alert already waiting as firing is dropped (from the inbox or earlier in the delivery); a
// resolved notice in between keeps the next firing one; other fingerprints are untouched; counted.
func TestMergeInbox(t *testing.T) {
	s := NewStorm(StormOptions{})
	end := t0
	sy := func(fp string, resolved bool) contract.Symptom {
		x := contract.Symptom{ID: fp, Fingerprint: fp}
		if resolved {
			x.EndsAt = &end
		}
		return x
	}
	inbox := []contract.Symptom{sy("a", false), sy("b", false), sy("b", true)}
	got := s.MergeInbox(inbox, []contract.Symptom{sy("a", false), sy("b", false), sy("b", false), sy("c", false), sy("c", false), sy("a", true), sy("a", false)})
	var ids []string
	for _, x := range got {
		r := ""
		if x.EndsAt != nil {
			r = "/resolved"
		}
		ids = append(ids, x.Fingerprint+r)
	}
	if strings.Join(ids, " ") != "b c a/resolved a" {
		t.Errorf("merged %v", ids)
	}
	var m strings.Builder
	_ = s.WriteMetrics(&m)
	if !strings.Contains(m.String(), "remedy_intake_inbox_merged_total 3\n") {
		t.Errorf("metrics %s", m.String())
	}
	if len(inbox) != 3 || inbox[2].EndsAt == nil {
		t.Error("inbox changed")
	}
}

// A fresh storm state (a `remedy once` process) counts the store's incidents opened within the window: the storm is on
// in its first round.
func TestStormFreshProcess(t *testing.T) {
	ctx := context.Background()
	p := &Policy{Storm: NewStorm(StormOptions{Threshold: 6, MaxPerRound: 1})}
	var st reader
	for i := range 5 {
		x := inc(fmt.Sprintf("r%d", i), intake.KindLatencyBurn, fmt.Sprintf("w%d", i), time.Duration(i)*time.Second)
		x.State, x.Diagnosis = admission.StateReportOnly, &contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "x"}}
		st = append(st, x)
	}
	todo := []port.Incident{inc("n1", intake.KindCrashLoop, "a", 0), inc("n2", intake.KindCrashLoop, "b", 0)}
	todo[0].Symptom.Target.Namespace, todo[1].Symptom.Target.Namespace = "x", "y"
	ds, err := p.Admit(ctx, append(st, todo...), admission.Input{Todo: todo, Now: t0.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if c, on := p.Storm.Current(); !on || c.Incidents != 7 {
		t.Fatalf("fresh process: %+v %v", c, on)
	}
	if diag, wait := actions(ds); len(diag) != 1 || wait != 1 {
		t.Errorf("diagnose %v, wait %d; want 1 and 1 (cap)", diag, wait)
	}
}
