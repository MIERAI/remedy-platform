package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/deadletter"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Switch dead_letter.max_failures (A5 step 3): the incidents' dead letters in the loop.

// flakyDiag: fails (an error, or a panic) while fail is set; then concludes with a landable fix. Counts its calls.
type flakyDiag struct {
	mu    sync.Mutex
	n     int
	fail  bool
	panic bool
}

func (d *flakyDiag) calls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n
}

func (d *flakyDiag) set(fail, panics bool) {
	d.mu.Lock()
	d.fail, d.panic = fail, panics
	d.mu.Unlock()
}

func (d *flakyDiag) Diagnose(_ context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	d.mu.Lock()
	d.n++
	fail, panics := d.fail, d.panic
	d.mu.Unlock()
	switch {
	case panics:
		panic("diagnoser plugin bug")
	case fail:
		return contract.Diagnosis{}, errors.New("model: upstream error: POST https://u:hunter2@llm.example/v1: 502")
	}
	return contract.Diagnosis{Schema: contract.SchemaDiagnosis, Symptom: s.ID, By: "ai",
		Conclusion: &contract.Conclusion{Category: "resource_limit_misconfiguration", Layer: contract.L1Config, Confidence: 0.9},
		Fix:        &contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "1Gi"}},
		Verify:     &contract.VerifySpec{Source: "prometheus", Query: "up", Expect: ">= 1", Within: "1h", Hold: "5m"}}, nil
}

func dlRig(t *testing.T, o Options, max int) (*cascadeRig, *flakyDiag, *deadletter.Policy) {
	t.Helper()
	g := newCascadeRig(t, o)
	d := &flakyDiag{fail: true}
	g.s.d.Diagnoser = d
	var p *deadletter.Policy
	if max > 0 {
		p = &deadletter.Policy{MaxFailures: max, Window: time.Hour}
		g.s.d.DeadLetters = p
	}
	return g, d, p
}

// A diagnosis that keeps failing: off (today) it is retried every pass, forever; on it is counted on the incident and
// parked report-only at max_failures — outcome, skipped line, metric — and the diagnoser is not called again.
func TestDeadLetterParksFailingDiagnosis(t *testing.T) {
	for _, max := range []int{0, 3} {
		g, d, p := dlRig(t, Options{}, max)
		a := occurrence(0)
		g.alert.set(a)
		var skipped []string
		for range 6 {
			r := g.once(t)
			skipped = append(skipped, r.Skipped...)
			g.clock.add(time.Minute)
		}
		incs := incidentsOf(t, g, a.Fingerprint)
		if len(incs) != 1 {
			t.Fatalf("max %d: %d incidents", max, len(incs))
		}
		inc := incs[0]
		if max == 0 {
			if d.calls() != 6 || inc.State != StateDiagnosing || inc.Symptom.Annotations[deadletter.AnnotationFailures] != "" {
				t.Fatalf("off: calls %d, state %s, annotations %v; want retried every pass, nothing counted", d.calls(), inc.State, inc.Symptom.Annotations)
			}
			continue
		}
		if d.calls() != 3 || inc.State != StateReportOnly || !admission.DeadLettered(inc) {
			t.Fatalf("on: calls %d, state %s; want parked report-only after 3", d.calls(), inc.State)
		}
		f := deadletter.Of(inc)
		if f == nil || f.Count != 3 || f.Step != deadletter.StepDiagnose || f.Cause != deadletter.CauseError || strings.Contains(f.Error, "hunter2") {
			t.Fatalf("failures %+v (the error must be redacted)", f)
		}
		if got := inc.Symptom.Annotations[admission.AnnotationDeadLetter]; got != "diagnose:error" {
			t.Errorf("mark %q", got)
		}
		if inc.Outcome == nil || inc.Outcome.State != contract.OutcomeReportOnly || !strings.Contains(inc.Outcome.Note, "3") {
			t.Errorf("outcome %+v", inc.Outcome)
		}
		if len(g.led.got) != 1 || len(skipped) != 1 {
			t.Errorf("ledger %d, skipped %v; want one outcome and one line", len(g.led.got), skipped)
		}
		var m strings.Builder
		_ = p.WriteMetrics(&m)
		if !strings.Contains(m.String(), `remedy_dead_letters_total{step="diagnose",cause="error"} 1`) {
			t.Errorf("metrics\n%s", m.String())
		}
	}
}

// The safety rule (a hard one): after parking, a diagnosis that would give a fix changes nothing — 0 proposals, 0
// PRs; and an incident carrying the mark that somehow reached the propose step is refused there too.
func TestDeadLetterParkedNeverProposed(t *testing.T) {
	g, d, _ := dlRig(t, Options{}, 2)
	a := occurrence(0)
	g.alert.set(a)
	g.once(t)
	g.once(t)
	d.set(false, false) // the diagnoser would now give a landable fix
	for range 3 {
		g.clock.add(time.Minute)
		g.once(t)
	}
	inc := incidentsOf(t, g, a.Fingerprint)[0]
	if d.calls() != 2 || len(g.prop.calls) != 0 || inc.State != StateReportOnly || inc.PR != nil {
		t.Fatalf("calls %d, proposals %d, state %s; want parked, never proposed", d.calls(), len(g.prop.calls), inc.State)
	}
	// the kernel's second line: a marked incident in a proposable state is refused by the propose step itself
	inc.State, inc.Outcome = StateDiagnosed, nil
	inc.Diagnosis = &contract.Diagnosis{Schema: contract.SchemaDiagnosis, By: "ai",
		Conclusion: &contract.Conclusion{Category: "resource_limit_misconfiguration", Layer: contract.L1Config},
		Fix:        &contract.FixSpec{Plugin: "gitops", Op: "set-resources"}}
	g.put(t, inc)
	r := g.once(t)
	if len(g.prop.calls) != 0 || len(r.PRs) != 0 || !strings.Contains(strings.Join(r.Errors, "\n"), "dead letter") {
		t.Fatalf("proposals %d, PRs %v, errors %v; want refused", len(g.prop.calls), r.PRs, r.Errors)
	}
}

// A parked incident ends when its alert clears (PR mode too, no reporter needed), so the next firing of the same
// alert opens a new incident with a fresh count instead of being swallowed (gap 2 does not apply to dead letters).
func TestDeadLetterClosesWhenAlertClears(t *testing.T) {
	g, d, _ := dlRig(t, Options{}, 2)
	g.s.d.Reporter = nil // PR mode without reports
	a := occurrence(0)
	g.alert.set(a)
	g.once(t)
	g.once(t)
	g.alert.set()
	g.clock.add(time.Minute)
	g.once(t)
	if got := incidentsOf(t, g, a.Fingerprint); len(got) != 1 || got[0].State != StateResolved {
		t.Fatalf("after the alert cleared: %+v, want resolved", got)
	}
	g.clock.add(30 * time.Minute)
	g.alert.set(occurrence(g.clock.now().Sub(t0)))
	if r := g.once(t); len(r.Opened) != 1 || d.calls() != 3 {
		t.Fatalf("re-fire: opened %v, calls %d; want a new incident diagnosed", r.Opened, d.calls())
	}
	// a pushed alert (no complete scanner): parked, then closed by Alertmanager's resolved notice
	g.alert.set()
	pushed := occurrence(g.clock.now().Sub(t0) + time.Minute)
	pushed.Fingerprint, pushed.ID, pushed.Source = "pushed-fp", "pushed-1", "alertmanager"
	for range 2 {
		if err := g.s.Accept(context.Background(), []contract.Symptom{pushed}); err != nil {
			t.Fatal(err)
		}
		g.clock.add(time.Minute)
		g.once(t)
	}
	parked := incidentsOf(t, g, "pushed-fp")
	if len(parked) != 1 || parked[0].State != StateReportOnly || !admission.DeadLettered(parked[0]) {
		t.Fatalf("pushed: %+v, want parked", parked)
	}
	end := g.clock.now()
	resolved := pushed
	resolved.EndsAt = &end
	if err := g.s.Accept(context.Background(), []contract.Symptom{resolved}); err != nil {
		t.Fatal(err)
	}
	g.once(t)
	if got, _ := g.store.GetIncident(context.Background(), parked[0].ID); got.State != StateResolved {
		t.Fatalf("resolved notice: %s", got.State)
	}
}

// A panicking diagnoser is counted (cause panic); a window that passed starts a new run; the count is on the stored
// incident, so a new server over the same store (a restart) goes on counting.
func TestDeadLetterPanicWindowAndRestart(t *testing.T) {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil))) // the panicking diagnoser logs a stack each time
	t.Cleanup(func() { slog.SetDefault(prev) })
	g, d, p := dlRig(t, Options{}, 3)
	d.set(false, true)
	a := occurrence(0)
	g.alert.set(a)
	g.once(t)
	g.once(t)
	f := deadletter.Of(incidentsOf(t, g, a.Fingerprint)[0])
	if f == nil || f.Count != 2 || f.Cause != deadletter.CausePanic {
		t.Fatalf("failures %+v", f)
	}
	g.clock.add(2 * time.Hour) // past the window: a new run
	g.once(t)
	if f := deadletter.Of(incidentsOf(t, g, a.Fingerprint)[0]); f.Count != 1 {
		t.Fatalf("after the window: %+v", f)
	}
	// restart: a new server, a new policy, the same store
	s2, err := New(g.s.d, g.s.o)
	if err != nil {
		t.Fatal(err)
	}
	s2.d.DeadLetters = &deadletter.Policy{MaxFailures: 3, Window: time.Hour}
	g.s = s2
	g.once(t)
	g.once(t)
	inc := incidentsOf(t, g, a.Fingerprint)[0]
	if inc.State != StateReportOnly || deadletter.Of(inc).Count != 3 || d.calls() != 5 {
		t.Fatalf("after restart: state %s, %+v, calls %d", inc.State, deadletter.Of(inc), d.calls())
	}
	var m strings.Builder
	_ = p.WriteMetrics(&m)
	if strings.Contains(m.String(), "remedy_dead_letters_total{") {
		t.Errorf("the first policy parked nothing:\n%s", m.String())
	}
}

// errProposer: the proposer errors every time (a code host down).
type errProposer struct{ n int }

func (p *errProposer) Propose(context.Context, port.Incident) (ProposeResult, error) {
	p.n++
	return ProposeResult{}, errors.New("forge: 502")
}

// The propose step's ordinary error (retried forever today) is counted and parked too (step propose).
func TestDeadLetterParksFailingProposal(t *testing.T) {
	g, d, _ := dlRig(t, Options{}, 2)
	d.set(false, false)
	ep := &errProposer{}
	g.s.d.Proposer = ep
	a := occurrence(0)
	g.alert.set(a)
	for range 4 {
		g.once(t)
		g.clock.add(time.Minute)
	}
	inc := incidentsOf(t, g, a.Fingerprint)[0]
	if ep.n != 2 || inc.State != StateReportOnly || inc.Symptom.Annotations[admission.AnnotationDeadLetter] != "propose:error" {
		t.Fatalf("proposer calls %d, state %s, mark %q", ep.n, inc.State, inc.Symptom.Annotations[admission.AnnotationDeadLetter])
	}
	if inc.Diagnosis == nil {
		t.Error("the diagnosis is kept on the parked incident")
	}
}

// The parked note is the catalog's.
func TestDeadLetterNoteLanguage(t *testing.T) {
	g, _, _ := dlRig(t, Options{}, 1)
	a := occurrence(0)
	g.alert.set(a)
	g.once(t)
	inc := incidentsOf(t, g, a.Fingerprint)[0]
	if want := i18n.T("deadletter.parked", 1, "0s", "diagnose", "error", deadletter.Of(inc).Error); inc.Outcome.Note != want {
		t.Errorf("note %q, want %q", inc.Outcome.Note, want)
	}
}

// Config: the block with max_failures turns the policy on; without it (or 0) off; nonsense refused.
func TestDeadLetterPolicyConfig(t *testing.T) {
	if (&Config{}).deadLetterPolicy() != nil || (&Config{DeadLetter: &DeadLetterConfig{}}).deadLetterPolicy() != nil {
		t.Error("off without max_failures")
	}
	p := (&Config{DeadLetter: &DeadLetterConfig{MaxFailures: 5, Window: Duration(time.Hour)}}).deadLetterPolicy()
	if p == nil || p.MaxFailures != 5 || p.Window != time.Hour {
		t.Errorf("policy %+v", p)
	}
	for _, bad := range []DeadLetterConfig{{MaxFailures: -1}, {Window: Duration(time.Hour)}, {MaxFailures: 1, Window: -1}} {
		if (&Config{DeadLetter: &bad}).checkDeadLetter() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

// badForge: Get errors (a code host outage) or panics; the rest as fakeForge.
type badForge struct {
	*fakeForge
	panics bool
	gets   int
}

func (f *badForge) Get(context.Context, string, string) (port.PR, error) {
	f.gets++
	if f.panics {
		panic("forge plugin bug")
	}
	return port.PR{}, errors.New("forge: 503")
}

// An incident with an open PR (or a fix already applied) is never parked: a forge that errors 10 times, or a PR poll
// that panics, leaves it pr-open — its PR stays tracked, its outcome is still the verifier's — and nothing is counted.
func TestDeadLetterNeverParksOpenPR(t *testing.T) {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	for _, panics := range []bool{false, true} {
		g, d, p := dlRig(t, Options{}, 2)
		d.set(false, false)
		a := occurrence(0)
		g.alert.set(a)
		g.once(t) // diagnosed with a fix → proposed → pr-open
		inc := incidentsOf(t, g, a.Fingerprint)[0]
		if inc.State != StatePROpen {
			t.Fatalf("setup: %s, want pr-open", inc.State)
		}
		bf := &badForge{fakeForge: g.prop.forge, panics: panics}
		g.s.d.Forge = bf
		errs := 0
		for range 10 {
			g.clock.add(time.Minute)
			errs += len(g.once(t).Errors)
		}
		inc = incidentsOf(t, g, a.Fingerprint)[0]
		if bf.gets != 10 || errs < 10 || inc.State != StatePROpen || inc.PR == nil || admission.DeadLettered(inc) || deadletter.Of(inc) != nil {
			t.Fatalf("panics %v: gets %d, errors %d, state %s, failures %+v; want still pr-open, nothing counted", panics, bf.gets, errs, inc.State, deadletter.Of(inc))
		}
		var m strings.Builder
		_ = p.WriteMetrics(&m)
		if strings.Contains(m.String(), "remedy_dead_letters_total{") {
			t.Errorf("panics %v: parked something:\n%s", panics, m.String())
		}
	}
}
