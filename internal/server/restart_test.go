package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/supervise"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

// resyncDiag: every diagnosis is the same drift: resync Deployment api.
type resyncDiag struct{}

func (resyncDiag) Diagnose(_ context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	return contract.Diagnosis{Schema: contract.SchemaDiagnosis, Symptom: s.ID, By: "rule", Rule: "drift",
		Conclusion: &contract.Conclusion{Category: "config_drift", Layer: contract.L1Config, Cause: "drift"},
		Fix:        &contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"kind": "Deployment", "name": "api"}},
		Verify:     &contract.VerifySpec{Source: "prometheus", Query: "up", Expect: ">= 1", Within: "1h", Hold: "5m"}}, nil
}

// stampedProposer: fakeProposer with the proposal's time (propose.Build sets it).
type stampedProposer struct {
	*fakeProposer
	now func() time.Time
}

func (p stampedProposer) Propose(ctx context.Context, inc port.Incident) (ProposeResult, error) {
	res, err := p.fakeProposer.Propose(ctx, inc)
	if res.Proposal != nil {
		res.Proposal.At = p.now()
	}
	return res, err
}

// gen2's case: one resync proposed again and again, the fault back each time ("fixed", then a new incident). With the
// repeat-fix limit (2 within 30m) the third and every later incident gets no PR: it is handed to a human with "tried 2
// times, ineffective", traced and counted. Off: a PR every time, as before.
func TestRepeatFixLimitStopsTheResyncLoop(t *testing.T) {
	run := func(repeat *decide.RepeatLimit) (prs int, last port.Incident, tr string) {
		g := newCascadeRig(t, Options{Repeat: repeat})
		g.s.d.Diagnoser = resyncDiag{}
		prop := stampedProposer{g.prop, g.clock.now}
		g.s.d.Proposer = prop
		dir := t.TempDir()
		g.s.d.Trace = &trace.Tracer{Dir: dir}
		for i := range 20 {
			id := "drift-" + string(rune('a'+i))
			sy := sym(id, intake.KindRolloutStuck, "shop", "api", time.Duration(i)*time.Minute)
			sy.StartsAt = g.clock.now().Add(-time.Minute)
			g.alert.set(sy)
			g.once(t)
			inc := g.state(id)
			if inc.ID == "" {
				t.Fatalf("%s: no incident", id)
			}
			if inc.State == StatePROpen { // "fixed": merged and resolved, and the alert clears
				inc.State = StateResolved
				g.put(t, inc)
			}
			last = inc
			g.alert.set()
			g.once(t)
			g.clock.add(time.Minute)
		}
		attempts, _ := trace.Load(dir)
		for _, a := range attempts {
			for _, e := range a.Of(trace.KindEscalate) {
				tr = e.Escalate.Kind + "/" + e.Escalate.To
			}
		}
		return prop.n, last, tr
	}
	if prs, last, _ := run(nil); prs != 20 || last.State != StateResolved {
		t.Fatalf("off: %d PRs (want 20), last %s", prs, last.State)
	}
	before := escalations[[2]string{EscalateRepeat, decide.RungHuman}]
	prs, last, tr := run(&decide.RepeatLimit{Limit: 2, Window: 30 * time.Minute})
	if prs != 2 {
		t.Fatalf("limit 2: %d PRs", prs)
	}
	if last.State != StateReportOnly || last.Outcome == nil || !strings.Contains(last.Outcome.Note, "gitops/resync") ||
		!strings.Contains(last.Outcome.Note, "2") || last.Diagnosis.Fix != nil {
		t.Fatalf("escalated: %s %+v", last.State, last.Outcome)
	}
	if tr != EscalateRepeat+"/"+decide.RungHuman {
		t.Fatalf("trace: %q", tr)
	}
	if escalations[[2]string{EscalateRepeat, decide.RungHuman}]-before != 18 {
		t.Fatalf("metric: %d", escalations[[2]string{EscalateRepeat, decide.RungHuman}]-before)
	}
}

// A context provider that crashes on every call: with the restart intensity (3 within 30m, back off 10m) it is called
// 3 times, then not until the backoff ends; the diagnoses go on without it. An incident whose diagnose step crashes
// every pass is handed to a human after 3. Off: called every pass.
func TestRestartIntensityBacksOff(t *testing.T) {
	calls := 0
	boom := providerFunc(func(context.Context, *contract.Symptom) error { calls++; panic("provider bug") })
	pass := func(g *cascadeRig, n int) {
		for range n {
			g.once(t)
			g.clock.add(time.Minute)
		}
	}
	g := newCascadeRig(t, Options{ReportOnly: true})
	g.s.d.Context = []port.ContextProvider{boom}
	g.alert.set(sym("x", intake.KindCrashLoop, "shop", "api", 0))
	g.s.d.Diagnoser = failingDiag{}
	pass(g, 6)
	if calls != 6 {
		t.Fatalf("off: %d calls, want 6", calls)
	}

	calls = 0
	g = newCascadeRig(t, Options{ReportOnly: true})
	restore2 := supervise.SetIntensity(supervise.Intensity{Limit: 3, Window: 30 * time.Minute, Backoff: 10 * time.Minute, Now: g.clock.now})
	defer restore2()
	g.s.d.Context = []port.ContextProvider{boom}
	g.s.d.Diagnoser = failingDiag{}
	g.alert.set(sym("x", intake.KindCrashLoop, "shop", "api", 0))
	pass(g, 8)
	if calls != 3 {
		t.Fatalf("intensity: %d calls in 8 passes, want 3 (then backing off)", calls)
	}
	pass(g, 6) // the backoff (10m after the last fault, at minute 2) is over at minute 12: tried once more
	if calls != 4 {
		t.Fatalf("after the backoff: %d calls, want 4", calls)
	}

	// an incident whose step crashes every pass: a human's after 3
	calls = 0
	g = newCascadeRig(t, Options{ReportOnly: true})
	restore3 := supervise.SetIntensity(supervise.Intensity{Limit: 3, Window: 30 * time.Minute, Backoff: 10 * time.Minute, Now: g.clock.now})
	defer restore3()
	g.s.d.Diagnoser = panicDiag{&calls}
	g.alert.set(sym("y", intake.KindCrashLoop, "shop", "api", 0))
	pass(g, 6)
	inc := g.state("y")
	if calls != 3 || inc.State != StateReportOnly || inc.Outcome == nil || !strings.Contains(inc.Outcome.Note, "3") {
		t.Fatalf("crash-looping incident: %d diagnoses, %s %+v", calls, inc.State, inc.Outcome)
	}
}

type providerFunc func(context.Context, *contract.Symptom) error

func (f providerFunc) Enrich(ctx context.Context, s *contract.Symptom) error { return f(ctx, s) }

// failingDiag: an error every time (the incident stays diagnosing and is retried every pass).
type failingDiag struct{}

func (failingDiag) Diagnose(context.Context, contract.Symptom) (contract.Diagnosis, error) {
	return contract.Diagnosis{}, errTest
}

type panicDiag struct{ n *int }

func (p panicDiag) Diagnose(context.Context, contract.Symptom) (contract.Diagnosis, error) {
	*p.n++
	panic("diagnoser bug")
}

var errTest = &supervise.Fault{Kind: "test", Name: "x", Cause: "error", Msg: "unavailable"}

// restart_limit: bad values are configuration errors; a valid section reaches the options; none = off.
func TestRestartLimitConfig(t *testing.T) {
	for _, body := range []string{
		"restart_limit: {repeat: {limit: 0, window: 30m}}\n",
		"restart_limit: {repeat: {limit: 2}}\n",
		"restart_limit: {repeat: {limit: 2, window: 30m, actions: {gitops/resync: {limit: 0, window: 1h}}}}\n",
		"restart_limit: {intensity: {limit: 3, window: 30m}}\n",
	} {
		if _, err := loadYAML(t, "rules: ["+absRulesDir(t)+"]\n"+body); err == nil || !strings.Contains(err.Error(), "restart_limit") {
			t.Errorf("%q: %v", body, err)
		}
	}
	c, err := loadYAML(t, "rules: ["+absRulesDir(t)+"]\nrestart_limit: {repeat: {limit: 2, window: 30m, actions: {gitops/resync: {limit: 1, window: 2h}}}, intensity: {limit: 3, window: 30m, backoff: 10m}}\n")
	if err != nil {
		t.Fatal(err)
	}
	r := c.repeatLimit()
	if r == nil || r.Limit != 2 || r.Window != 30*time.Minute || r.Bound("gitops/resync").Window != 2*time.Hour {
		t.Fatalf("repeat: %+v", r)
	}
	if in, ok := c.intensity(); !ok || in.Limit != 3 || in.Backoff != 10*time.Minute {
		t.Fatalf("intensity: %+v %v", in, ok)
	}
	c, _ = loadYAML(t, "rules: ["+absRulesDir(t)+"]\n")
	if _, ok := c.intensity(); c.repeatLimit() != nil || ok {
		t.Fatal("no section: not off")
	}
}

func absRulesDir(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs("../../rules")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// B2: the repeat-fix limit is checked again when a deferred proposal is proposed later. Incident a is diagnosed while
// the history is empty and deferred (the PR rate limit); meanwhile incident b opens the same action on the same object.
// With limit 1 a must not open a second PR when it is proposed again: it is handed to a human.
func TestRepeatLimitRecheckedOnDeferredRepropose(t *testing.T) {
	g := newCascadeRig(t, Options{Repeat: &decide.RepeatLimit{Limit: 1, Window: time.Hour}})
	g.s.d.Diagnoser = resyncDiag{}
	prop := stampedProposer{g.prop, g.clock.now}
	g.s.d.Proposer = prop
	sy := sym("a", intake.KindRolloutStuck, "shop", "api", 0)
	sy.StartsAt = g.clock.now().Add(-time.Minute)
	g.alert.set(sy)
	g.prop.held = "rate limit"
	g.once(t)
	a := g.state("a")
	if a.State != StateProposed || a.Proposal == nil {
		t.Fatalf("a: %s %+v", a.State, a.Proposal)
	}
	// another incident opened (and finished) the same action on the same object in the meantime
	b := a
	b.ID, b.State = "b", StateResolved
	b.Symptom.ID, b.Symptom.Fingerprint = "b", "b"
	bp := *a.Proposal
	bp.Incident, bp.At = "b", g.clock.now()
	b.Proposal, b.PR = &bp, &port.PR{ID: "pr-b", State: "merged"}
	g.put(t, b)
	g.clock.add(time.Minute)
	g.prop.held = ""
	g.once(t)
	a = g.state("a")
	if prop.n != 0 || a.State != StateReportOnly || a.PR != nil || a.Diagnosis.Fix != nil ||
		a.Outcome == nil || !strings.Contains(a.Outcome.Note, "gitops/resync") {
		t.Fatalf("a re-proposed past the limit: PRs %d, state %s, pr %+v, outcome %+v", prop.n, a.State, a.PR, a.Outcome)
	}
}
