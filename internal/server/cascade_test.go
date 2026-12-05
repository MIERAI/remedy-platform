package server

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/alerthistory"
	"github.com/MIERAI/remedy-platform/internal/context/kubestate"
	"github.com/MIERAI/remedy-platform/internal/context/saturation"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
	"github.com/MIERAI/remedy-platform/internal/store"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

// firing: a complete scanner whose firing alerts the test sets.
type firing struct {
	mu sync.Mutex
	ss []contract.Symptom
}

func (f *firing) Name() string   { return "alerts" }
func (f *firing) Complete() bool { return true }
func (f *firing) Scan(context.Context, time.Time) ([]contract.Symptom, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]contract.Symptom(nil), f.ss...), nil
}
func (f *firing) set(ss ...contract.Symptom) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ss = ss
}

// slowDiag: records the order of diagnoses and the most that ran at once; concludes L1 with a fix on the target.
type slowDiag struct {
	mu        sync.Mutex
	order     []string
	running   int
	maxAtOnce int
	delay     time.Duration
	target    map[string]*contract.Target // symptom id → diagnosis target (cause elsewhere)
	startedAt map[string]time.Time
	honourCtx bool            // the delay ends early when the context does (like a model call)
	skip      map[string]bool // symptom ids that fail (stay diagnosing)
	noFix     map[string]bool // symptom ids concluded without a fix
}

func (d *slowDiag) Diagnose(ctx context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	d.mu.Lock()
	if d.skip[s.ID] {
		d.mu.Unlock()
		return contract.Diagnosis{}, fmt.Errorf("model busy")
	}
	d.order = append(d.order, s.ID)
	if d.startedAt == nil {
		d.startedAt = map[string]time.Time{}
	}
	d.startedAt[s.ID] = time.Now()
	d.running++
	d.maxAtOnce = max(d.maxAtOnce, d.running)
	d.mu.Unlock()
	if d.honourCtx {
		select {
		case <-time.After(d.delay):
		case <-ctx.Done():
			d.mu.Lock()
			d.running--
			d.mu.Unlock()
			return contract.Diagnosis{}, ctx.Err()
		}
	} else {
		time.Sleep(d.delay)
	}
	d.mu.Lock()
	d.running--
	t := d.target[s.ID]
	noFix := d.noFix[s.ID]
	d.mu.Unlock()
	if noFix {
		return contract.Diagnosis{Schema: contract.SchemaDiagnosis, Symptom: s.ID, By: "rule", Target: t,
			Conclusion: &contract.Conclusion{Category: "scheduling_failure", Layer: contract.L1Config, Confidence: 0.9}}, nil
	}
	return contract.Diagnosis{Schema: contract.SchemaDiagnosis, Symptom: s.ID, By: "ai", Target: t,
		Conclusion: &contract.Conclusion{Category: "resource_limit_misconfiguration", Layer: contract.L1Config, Confidence: 0.9},
		Fix:        &contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "1Gi"}},
		Verify:     &contract.VerifySpec{Source: "prometheus", Query: "up", Expect: ">= 1", Within: "1h", Hold: "5m"}}, nil
}

func (d *slowDiag) diagnosed() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.order...)
}

// unsafeLedger: appends without a lock — the race detector fails the test if outcomes are recorded concurrently.
type unsafeLedger struct{ got []contract.Outcome }

func (l *unsafeLedger) RecordOutcome(_ context.Context, o contract.Outcome, _ *contract.Case) (port.PR, error) {
	l.got = append(l.got, o)
	return port.PR{}, nil
}
func (l *unsafeLedger) Outcomes(context.Context, string, string, int) ([]contract.Outcome, error) {
	return nil, nil
}

type nopReporter struct {
	mu sync.Mutex
	n  int
}

func (r *nopReporter) Report(context.Context, port.Incident) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	return "r", nil
}
func (r *nopReporter) Closed(context.Context, port.Incident, time.Time, string) error { return nil }

var t0 = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

func sym(id, kind, ns, name string, start time.Duration) contract.Symptom {
	return contract.Symptom{Schema: contract.SchemaSymptom, ID: id, Fingerprint: id, Kind: kind, Source: "prometheus-alerts",
		StartsAt: t0.Add(start), Target: contract.Target{Kind: "k8s-workload", Namespace: ns, Name: name, Repo: "r"}}
}

type cascadeRig struct {
	s     *Server
	alert *firing
	diag  *slowDiag
	store *store.Store
	clock *clock
	led   *unsafeLedger
	prop  *fakeProposer
}

func newCascadeRig(t *testing.T, o Options) *cascadeRig {
	t.Helper()
	g := &cascadeRig{alert: &firing{}, diag: &slowDiag{target: map[string]*contract.Target{}},
		clock: &clock{t: t0.Add(5 * time.Minute)}, led: &unsafeLedger{}}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	g.store = st
	forge := &fakeForge{prs: map[string]port.PR{}}
	g.prop = &fakeProposer{forge: forge}
	g.s, err = New(Deps{Scanners: []intake.Scanner{g.alert}, Diagnoser: g.diag, Store: g.store, Ledger: g.led,
		Reporter: &nopReporter{}, Proposer: g.prop, Forge: forge, Verifier: verifierStub(), Now: g.clock.now}, o)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *cascadeRig) once(t *testing.T) Report {
	t.Helper()
	r, err := g.s.Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (g *cascadeRig) state(id string) port.Incident {
	all, _ := g.store.ListByState(context.Background(), StateOpen, StateDiagnosing, StateDiagnosed, StateProposed, StatePROpen,
		StateResolved, StateReportOnly, StateNoFix)
	for _, i := range all {
		if i.Symptom.ID == id {
			return i
		}
	}
	return port.Incident{}
}

var hold = Cascade{Hold: true, Window: 15 * time.Minute, HoldTimeout: 10 * time.Minute}

// Likely roots first: object-state symptoms, then by onset; a pure SLO burn that started earlier still waits.
func TestCascadeOrderRootFirst(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true})
	g.alert.set(
		sym("slo-a", intake.KindLatencyBurn, "shop", "frontend", 0),
		sym("slo-b", intake.KindAvailabilityBurn, "shop", "checkout", time.Minute),
		sym("crash", intake.KindCrashLoop, "shop", "db", 3*time.Minute),
		sym("ready", intake.KindPodNotReady, "shop", "cache", 2*time.Minute),
	)
	g.once(t)
	want := []string{"ready", "crash", "slo-a", "slo-b"}
	if got := g.diag.diagnosed(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order %v, want %v", got, want)
	}
}

// A known dependency (an earlier diagnosis put the cause in it) goes before its callers.
func TestCascadeOrderDependencyFirst(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true})
	// pass 1: the caller is diagnosed, cause in "users"; its incident stays reported while firing
	g.diag.target["caller"] = &contract.Target{Kind: "Service", Name: "users", Namespace: "shop"}
	g.alert.set(sym("caller", intake.KindLatencyBurn, "shop", "frontend", 0))
	g.once(t)
	// pass 2: two new SLO burns; the one on the dependency goes first although it started later
	g.alert.set(sym("caller", intake.KindLatencyBurn, "shop", "frontend", 0),
		sym("other", intake.KindLatencyBurn, "shop", "search", time.Minute),
		sym("dep", intake.KindAvailabilityBurn, "shop", "users", 2*time.Minute))
	g.once(t)
	got := g.diag.diagnosed()
	if strings.Join(got, ",") != "caller,dep,other" {
		t.Fatalf("order %v", got)
	}
}

// Hold: downstream SLO burns wait for the root; their alerts clear while the root is open → closed as resolved by
// the root, without a diagnosis.
func TestCascadeHoldResolvedByRoot(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	root := sym("root", intake.KindCrashLoop, "shop", "db", 0)
	down := []contract.Symptom{root}
	for _, n := range []string{"a", "b", "c"} {
		down = append(down, sym("slo-"+n, intake.KindAvailabilityBurn, "shop", n, 2*time.Minute))
	}
	g.alert.set(down...)
	r := g.once(t)
	if got := g.diag.diagnosed(); len(got) != 1 || got[0] != "root" || len(r.Held) != 3 {
		t.Fatalf("pass 1: diagnosed %v, held %v", got, r.Held)
	}
	// the root's fix takes effect: the downstream alerts clear, the root's last
	g.clock.add(3 * time.Minute)
	g.alert.set(root)
	r = g.once(t)
	if got := g.diag.diagnosed(); len(got) != 1 {
		t.Fatalf("pass 2 diagnosed %v", got)
	}
	for _, n := range []string{"a", "b", "c"} {
		inc := g.state("slo-" + n)
		if inc.State != StateResolved || inc.Diagnosis != nil {
			t.Fatalf("slo-%s: %s", n, inc.State)
		}
	}
	if len(r.Skipped) != 3 || !strings.Contains(r.Skipped[0], g.state("root").ID) {
		t.Fatalf("skipped %v", r.Skipped)
	}
}

// The root ends while a downstream alert still fires: that one is diagnosed normally.
func TestCascadeHoldReleasedWhenRootEnds(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	root := sym("root", intake.KindCrashLoop, "shop", "db", 0)
	slo := sym("slo", intake.KindLatencyBurn, "shop", "frontend", time.Minute)
	g.alert.set(root, slo)
	g.once(t)
	g.clock.add(time.Minute)
	g.alert.set(slo) // the root's alert cleared; the SLO still burns
	g.once(t)        // root closed (symptom gone)
	g.clock.add(time.Minute)
	g.once(t)
	if got := g.diag.diagnosed(); strings.Join(got, ",") != "root,slo" {
		t.Fatalf("diagnosed %v", got)
	}
}

// Negative: two independent faults at the same time are both diagnosed — in different namespaces at once, in the
// same namespace (the hold guessed wrong) after the hold timeout at the latest.
func TestCascadeIndependentFaultsBothDiagnosed(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	g.alert.set(sym("crash", intake.KindCrashLoop, "shop", "db", 0), sym("other-ns", intake.KindLatencyBurn, "blog", "web", 0))
	g.once(t)
	if got := g.diag.diagnosed(); strings.Join(got, ",") != "crash,other-ns" {
		t.Fatalf("different namespaces: %v", got)
	}

	g = newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	crash := sym("crash", intake.KindCrashLoop, "shop", "db", 0)
	slo := sym("slo", intake.KindLatencyBurn, "shop", "search", 0) // an unrelated fault, also firing
	g.alert.set(crash, slo)
	g.once(t)
	g.clock.add(5 * time.Minute)
	g.once(t)
	if got := g.diag.diagnosed(); len(got) != 1 {
		t.Fatalf("held before the timeout: %v", got)
	}
	g.clock.add(5 * time.Minute) // the root concluded without a fix: the slo is explained by it meanwhile
	g.once(t)
	if got := g.diag.diagnosed(); len(got) != 1 || g.state("slo").Diagnosis == nil || g.state("slo").Diagnosis.By != ByCascade {
		t.Fatalf("explained: %v", got)
	}
	g.clock.add(25 * time.Minute) // still firing after the explained timeout: diagnosed on its own, with the root as context
	g.once(t)
	g.once(t)
	if got := g.diag.diagnosed(); strings.Join(got, ",") != "crash,slo" || !strings.Contains(g.state("slo").Symptom.Annotations[AnnotationCascadeRoot], "likely root") {
		t.Fatalf("same namespace, after the explained timeout: %v", got)
	}
	// and outside the time window there is no hold at all
	g = newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	g.clock.add(time.Hour)
	g.alert.set(sym("crash", intake.KindCrashLoop, "shop", "db", 0), sym("late", intake.KindLatencyBurn, "shop", "search", 50*time.Minute))
	g.once(t)
	if got := g.diag.diagnosed(); len(got) != 2 {
		t.Fatalf("outside the window: %v", got)
	}
}

// Workers: at most N diagnoses at once, every incident diagnosed once, outcomes recorded one at a time (-race).
func TestCascadeWorkers(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Workers: 3})
	g.diag.delay = 30 * time.Millisecond
	var ss []contract.Symptom
	for i := range 8 {
		ss = append(ss, sym(string(rune('a'+i)), intake.KindLatencyBurn, "ns"+string(rune('a'+i)), "w", 0))
	}
	g.alert.set(ss...)
	r := g.once(t)
	if g.diag.maxAtOnce < 2 || g.diag.maxAtOnce > 3 {
		t.Fatalf("at once: %d", g.diag.maxAtOnce)
	}
	if len(g.diag.diagnosed()) != 8 || len(g.led.got) != 8 || len(r.Outcomes) != 8 || len(r.Errors) != 0 {
		t.Fatalf("diagnosed %d, ledger %d, outcomes %d, errors %v", len(g.diag.diagnosed()), len(g.led.got), len(r.Outcomes), r.Errors)
	}
}

// Target lock: two incidents whose fixes edit the same workload — one PR; the other waits until that one ends.
func TestCascadeTargetLock(t *testing.T) {
	g := newCascadeRig(t, Options{Workers: 2})
	g.alert.set(sym("a", intake.KindCrashLoop, "shop", "db", 0), sym("b", intake.KindRolloutStuck, "shop", "db", time.Minute),
		sym("c", intake.KindCrashLoop, "shop", "web", 0))
	r := g.once(t)
	if len(r.PRs) != 2 || len(r.Held) != 1 || !strings.HasPrefix(r.Held[0], g.state("b").ID+" ⏸ "+g.state("a").ID) {
		t.Fatalf("PRs %v, held %v", r.PRs, r.Held)
	}
	if st := g.state("b").State; st != StateDiagnosed {
		t.Fatalf("b: %s", st)
	}
}

func verifierStub() *verify.Verifier {
	return &verify.Verifier{Sources: Sources{}, Hold: verify.NewMemHold()}
}

// Continuous admission: a root alert that fires while a burst of symptom incidents is being diagnosed is admitted
// at the next re-scan and goes ahead of every symptom incident not started yet — its wait does not depend on how
// long the pass is; the pending symptom incidents of its namespace are held.
func TestRootAdmittedMidPass(t *testing.T) {
	for _, burst := range []int{6, 24} {
		g := newCascadeRig(t, Options{ReportOnly: true, Workers: 2, Rescan: 20 * time.Millisecond, Cascade: hold})
		g.diag.delay = 100 * time.Millisecond
		var ss []contract.Symptom
		for i := range burst {
			ss = append(ss, sym(fmt.Sprintf("slo-%02d", i), intake.KindAvailabilityBurn, "shop", fmt.Sprintf("svc%02d", i), 0))
		}
		g.alert.set(ss...)
		firedc := make(chan time.Time, 1)
		go func() {
			time.Sleep(70 * time.Millisecond) // mid-pass
			firedc <- time.Now()
			g.alert.set(append(append([]contract.Symptom(nil), ss...), sym("root", intake.KindPodNotReady, "shop", "db", time.Minute))...)
		}()
		start := time.Now()
		r := g.once(t)
		fired := <-firedc
		pass := time.Since(start)
		g.diag.mu.Lock()
		at, ok := g.diag.startedAt["root"]
		n := len(g.diag.order)
		g.diag.mu.Unlock()
		if !ok {
			t.Fatalf("burst %d: root not diagnosed in the pass", burst)
		}
		// at most one re-scan tick plus one diagnosis in flight (a worker frees up), with slack for slow CI runners and
		// the race detector — far below the pass (300 ms for 6, 1.2 s for 24)
		if wait := at.Sub(fired); wait > 400*time.Millisecond {
			t.Errorf("burst %d: root waited %s (pass %s)", burst, wait, pass)
		}
		if n >= burst+1 || len(r.Held) == 0 {
			t.Errorf("burst %d: diagnosed %d, held %v: the pending symptom incidents were not held", burst, n, r.Held)
		}
	}
}

// Between passes (serve): a firing alert without an open incident starts the next pass; known ones do not.
func TestNewWorkBetweenPasses(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true})
	if g.s.newWork(context.Background()) {
		t.Fatal("new work with no alerts")
	}
	g.alert.set(sym("a", intake.KindLatencyBurn, "shop", "web", 0))
	if !g.s.newWork(context.Background()) {
		t.Fatal("a new alert is no new work")
	}
	g.once(t)
	if g.s.newWork(context.Background()) {
		t.Fatal("an alert with an open (reported) incident is new work")
	}
}

// pass_max is a hard bound: a diagnosis still running then is cancelled; the incident stays diagnosing and is
// diagnosed again on the next pass.
func TestPassMaxHard(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, PassMax: 100 * time.Millisecond, Rescan: 20 * time.Millisecond})
	g.diag.delay = 2 * time.Second
	g.diag.honourCtx = true
	g.alert.set(sym("slow", intake.KindLatencyBurn, "shop", "web", 0))
	start := time.Now()
	g.once(t)
	if el := time.Since(start); el > time.Second {
		t.Fatalf("pass took %s", el)
	}
	if st := g.state("slow").State; st != StateDiagnosing {
		t.Fatalf("state %s", st)
	}
}

func chronic(s contract.Symptom, worse string) contract.Symptom {
	s.Target.Labels = map[string]string{alerthistory.LabelChronic: "1", alerthistory.LabelFiringFrac: "0.85", alerthistory.LabelWorse: worse}
	return s
}

// A chronic alert that did not get worse is a weak root: the fresh root goes first, a chronic service-level alert
// last; a chronic alert that clearly got worse is a root candidate like any other.
func TestCascadeChronicAlertsWeak(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	g.alert.set(
		chronic(sym("noisy-proxy", intake.KindCrashLoop, "shop", "proxy", -2*time.Hour), "0"),
		sym("scaled-zero", intake.KindRolloutStuck, "shop", "accounting", time.Minute),
		chronic(sym("noisy-slo", intake.KindAvailabilityBurn, "shop", "web", -3*time.Hour), "0"),
		sym("slo", intake.KindAvailabilityBurn, "blog", "web", 0),
	)
	g.once(t)
	// the chronic SLO burn started hours before the window: not held, diagnosed last
	if got := strings.Join(g.diag.diagnosed(), ","); got != "scaled-zero,noisy-proxy,slo,noisy-slo" {
		t.Fatalf("order %s", got)
	}
	// negative: worse → a root again, first by onset
	g = newCascadeRig(t, Options{ReportOnly: true})
	g.alert.set(sym("scaled-zero", intake.KindRolloutStuck, "shop", "accounting", time.Minute),
		chronic(sym("worse-proxy", intake.KindCrashLoop, "shop", "proxy", 0), "1"))
	g.once(t)
	if got := strings.Join(g.diag.diagnosed(), ","); got != "worse-proxy,scaled-zero" {
		t.Fatalf("order %s", got)
	}
}

// A chronic root candidate that did not get worse holds nothing; the same incident fresh does.
func TestCascadeChronicHoldsNothing(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	g.alert.set(chronic(sym("noisy", intake.KindCrashLoop, "shop", "proxy", 0), "0"), sym("slo", intake.KindLatencyBurn, "shop", "web", time.Minute))
	if r := g.once(t); len(r.Held) != 0 || len(g.diag.diagnosed()) != 2 {
		t.Fatalf("held %v, diagnosed %v", r.Held, g.diag.diagnosed())
	}
}

func readinessOnlySym(id, ns, name string, start time.Duration) contract.Symptom {
	s := sym(id, intake.KindPodNotReady, ns, name, start)
	s.Target.Labels = map[string]string{kubestate.LabelReadinessOnly: "1"}
	return s
}

// A caller whose pods run but fail readiness (its probe checks the callee) waits behind a callee whose pods cannot
// run; two readiness-only incidents with no root among them are both diagnosed.
func TestCascadeReadinessOnlyHeld(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	g.alert.set(readinessOnlySym("caller", "shop", "nginx", 0), sym("callee", intake.KindPodNotReady, "shop", "users", time.Minute))
	r := g.once(t)
	if got := strings.Join(g.diag.diagnosed(), ","); got != "callee" || len(r.Held) != 1 {
		t.Fatalf("diagnosed %s, held %v", got, r.Held)
	}
	g = newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	g.alert.set(readinessOnlySym("a", "shop", "nginx", 0), readinessOnlySym("b", "shop", "web", 0))
	g.once(t)
	if got := g.diag.diagnosed(); len(got) != 2 {
		t.Fatalf("diagnosed %v", got)
	}
}

// A held incident whose root concluded without a fix is explained by the root at once (no model call), and is
// diagnosed on its own only if its alert outlives the root.
func TestCascadeExplainedByRoot(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	root := sym("root", intake.KindPodNotReady, "shop", "users", 0)
	slo := sym("slo", intake.KindLatencyBurn, "shop", "nginx", time.Minute)
	g.alert.set(root, slo)
	g.once(t) // root diagnosed (report-only), slo held
	g.clock.add(time.Minute)
	g.once(t) // root concluded without a fix: slo explained
	inc := g.state("slo")
	if got := g.diag.diagnosed(); len(got) != 1 || inc.State != StateNoFix || inc.Diagnosis == nil || inc.Diagnosis.By != ByCascade ||
		inc.Diagnosis.Target == nil || inc.Diagnosis.Target.Name != "users" || inc.Symptom.Annotations[AnnotationExplainedBy] != g.state("root").ID {
		t.Fatalf("diagnosed %v, slo %s %+v", got, inc.State, inc.Diagnosis)
	}
	// still explained while the root is open
	g.clock.add(20 * time.Minute)
	g.once(t)
	if got := g.diag.diagnosed(); len(got) != 1 {
		t.Fatalf("diagnosed %v", got)
	}
	// the root's alert clears, the slo still burns: opened again and diagnosed on its own
	g.alert.set(slo)
	g.once(t) // root closed
	g.clock.add(time.Minute)
	g.once(t)
	if got := strings.Join(g.diag.diagnosed(), ","); got != "root,slo" {
		t.Fatalf("diagnosed %s", got)
	}
}

// A root still without a conclusion: the held incident is diagnosed after the timeout, with the root in its context.
func TestCascadeTimeoutCarriesRootContext(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	root := sym("root", intake.KindPodNotReady, "shop", "users", 0)
	g.alert.set(root)
	g.once(t)
	// the root is open again without a conclusion (e.g. re-diagnosing): fake it
	ri := g.state("root")
	ri.State, ri.Diagnosis = StateDiagnosing, nil
	if err := g.store.PutIncident(context.Background(), ri); err != nil {
		t.Fatal(err)
	}
	g.alert.set(root, sym("slo", intake.KindLatencyBurn, "shop", "nginx", time.Minute))
	g.diag.mu.Lock()
	g.diag.order = nil
	g.diag.mu.Unlock()
	g.diag.skip = map[string]bool{"root": true}
	g.once(t) // slo held
	g.clock.add(11 * time.Minute)
	g.once(t)
	inc := g.state("slo")
	if inc.Diagnosis == nil || !strings.Contains(inc.Symptom.Annotations[AnnotationCascadeRoot], ri.ID) {
		t.Fatalf("slo %s: %+v", inc.State, inc.Symptom.Annotations)
	}
}

// PR mode, the AIOpsLab assign-node shape: the callee's pods cannot be scheduled (pod-not-ready, concluded without a
// landable fix → report-only); the caller's probe incident opens 20 s later. It is explained by the root (linked in
// the store: remedy.held_by / remedy.explained_by, diagnosis by cascade with the root's target) — no model call — and
// it is diagnosed on its own once the root's alert is gone while its own still fires.
func TestCascadePRModeReportOnlyRootExplains(t *testing.T) {
	g := newCascadeRig(t, Options{Cascade: hold})
	g.diag.noFix = map[string]bool{"users": true}
	root := sym("users", intake.KindPodNotReady, "social", "user-service", 0)
	g.alert.set(root)
	g.once(t)
	if st := g.state("users").State; st != StateReportOnly {
		t.Fatalf("root %s", st)
	}
	probe := sym("probe", intake.KindProbeFailure, "social", "nginx-thrift", 20*time.Second)
	g.alert.set(root, probe)
	g.once(t)
	inc := g.state("probe")
	if got := g.diag.diagnosed(); len(got) != 1 || inc.State != StateNoFix || inc.Diagnosis == nil || inc.Diagnosis.By != ByCascade ||
		inc.Diagnosis.Target == nil || inc.Diagnosis.Target.Name != "user-service" || inc.Symptom.Annotations[AnnotationExplainedBy] == "" {
		t.Fatalf("diagnosed %v, probe %s %+v %v", got, inc.State, inc.Diagnosis, inc.Symptom.Annotations)
	}
	// the root's alert is gone (PR mode: report-only stays report-only), the probe still fails: diagnosed on its own
	g.alert.set(probe)
	g.clock.add(time.Minute)
	g.once(t)
	g.once(t)
	if got := strings.Join(g.diag.diagnosed(), ","); got != "users,probe" {
		t.Fatalf("diagnosed %s", got)
	}
}

type satQ struct {
	mu  sync.Mutex
	thr float64
	n   int
}

func (q *satQ) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if strings.Contains(expr, "cfs_throttled") {
		q.n++
		return []prometheus.Sample{{Labels: map[string]string{"pod": "mongodb-7d9f8c6b5c-x2k4p"}, Value: q.thr}}, nil
	}
	return nil, nil
}

// A burst of service-level incidents with no root among them: the namespace scan finds the throttled database and
// opens a synthetic root candidate — first in order, holding the burst. Healthy workloads: no synthetic incident.
func TestBurstScanSyntheticRoot(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	q := &satQ{thr: 0.9}
	g.s.d.Saturation = &saturation.Scanner{Q: q}
	var ss []contract.Symptom
	for i := range 4 {
		ss = append(ss, sym(fmt.Sprintf("slo-%d", i), intake.KindAvailabilityBurn, "hotel", fmt.Sprintf("svc%d", i), time.Duration(i)*time.Second))
	}
	g.alert.set(ss...)
	r := g.once(t)
	got := g.diag.diagnosed()
	if len(got) != 1 || !strings.HasPrefix(got[0], "saturation/hotel/mongodb/") || len(r.Held) != 4 {
		t.Fatalf("diagnosed %v, held %v", got, r.Held)
	}
	syn, err := g.store.FindOpenByFingerprint(context.Background(), "saturation/hotel/mongodb")
	if err != nil || syn == nil || syn.Symptom.Kind != KindSaturation || !strings.Contains(syn.Symptom.Annotations[AnnotationSaturation], "cpu_throttled") {
		t.Fatalf("synthetic %+v %v", syn, err)
	}
	// the saturation stops: the synthetic incident is resolved (like an alert that cleared)
	q.mu.Lock()
	q.thr = 0.1
	q.mu.Unlock()
	g.alert.set()
	g.once(t)
	if inc, _ := g.store.GetIncident(context.Background(), syn.ID); inc == nil || inc.State != StateResolved {
		t.Fatalf("synthetic after: %+v", inc)
	}

	// negative: the same burst, all workloads healthy → no synthetic incident, the burst is diagnosed
	g = newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	g.s.d.Saturation = &saturation.Scanner{Q: &satQ{thr: 0.1}}
	g.alert.set(ss...)
	g.once(t)
	if got := g.diag.diagnosed(); len(got) != 4 {
		t.Fatalf("healthy: diagnosed %v", got)
	}
	// fewer than 3 or a root already open: no scan at all
	g = newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	q = &satQ{thr: 0.9}
	g.s.d.Saturation = &saturation.Scanner{Q: q}
	g.alert.set(append(ss[:2:2], sym("root", intake.KindCrashLoop, "hotel", "db", 0))...)
	g.once(t)
	if q.n != 0 {
		t.Fatalf("scanned %d times", q.n)
	}
}
