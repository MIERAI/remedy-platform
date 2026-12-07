package server

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/store"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

// firing: a complete scanner whose firing alerts the test sets.
type firing struct {
	mu    sync.Mutex
	ss    []contract.Symptom
	scans int // Scan calls so far
}

func (f *firing) Name() string   { return "alerts" }
func (f *firing) Complete() bool { return true }
func (f *firing) Scan(context.Context, time.Time) ([]contract.Symptom, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scans++
	return append([]contract.Symptom(nil), f.ss...), nil
}
func (f *firing) scanCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.scans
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
	honourCtx bool // the delay ends early when the context does (like a model call)
	// gate: when set, a diagnosis does not take delay but waits for one receive on it (close it to release all) — a
	// test that decides when diagnoses finish instead of racing the clock
	gate chan struct{}
}

func (d *slowDiag) startedCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.order)
}

func (d *slowDiag) Diagnose(ctx context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	d.mu.Lock()
	d.order = append(d.order, s.ID)
	if d.startedAt == nil {
		d.startedAt = map[string]time.Time{}
	}
	d.startedAt[s.ID] = time.Now()
	d.running++
	d.maxAtOnce = max(d.maxAtOnce, d.running)
	d.mu.Unlock()
	if d.gate != nil {
		select {
		case <-d.gate:
		case <-ctx.Done():
		}
	} else if d.honourCtx {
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
	d.mu.Unlock()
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

func (g *cascadeRig) put(t *testing.T, inc port.Incident) {
	t.Helper()
	if err := g.store.PutIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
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
	g.clock.add(5 * time.Minute) // hold timeout from the incident's creation
	g.once(t)
	if got := g.diag.diagnosed(); strings.Join(got, ",") != "crash,slo" {
		t.Fatalf("same namespace, after the timeout: %v", got)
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
		g := newCascadeRig(t, Options{ReportOnly: true, Workers: 2, Rescan: 5 * time.Millisecond, Cascade: hold})
		g.diag.gate = make(chan struct{})
		var ss []contract.Symptom
		for i := range burst {
			ss = append(ss, sym(fmt.Sprintf("slo-%02d", i), intake.KindAvailabilityBurn, "shop", fmt.Sprintf("svc%02d", i), 0))
		}
		g.alert.set(ss...)
		type result struct {
			r   Report
			err error
		}
		done := make(chan result, 1)
		go func() {
			r, err := g.s.Once(context.Background())
			done <- result{r, err}
		}()
		// no clock: every step waits for a condition, and the diagnoses finish only when the test lets them
		eventually := func(what string, ok func() bool) {
			t.Helper()
			deadline := time.Now().Add(30 * time.Second)
			for !ok() {
				if time.Now().After(deadline) {
					t.Fatalf("burst %d: %s", burst, what)
				}
				time.Sleep(time.Millisecond)
			}
		}
		eventually("both workers did not start a diagnosis", func() bool { return g.diag.startedCount() == 2 })
		// the root fires mid-pass, while both workers are busy with symptom incidents
		g.alert.set(append(append([]contract.Symptom(nil), ss...), sym("root", intake.KindPodNotReady, "shop", "db", time.Minute))...)
		eventually("the root incident was not opened", func() bool { return g.state("root").ID != "" })
		// a re-scan that started after the root was opened began after the one that opened it had rebuilt the queue
		c := g.alert.scanCount()
		eventually("no re-scan after the root was opened", func() bool { return g.alert.scanCount() > c })
		g.diag.gate <- struct{}{} // one worker is free: the next diagnosis must be the root, not the next symptom
		eventually("no diagnosis started after one finished", func() bool { return g.diag.startedCount() == 3 })
		order := g.diag.diagnosed()
		if order[2] != "root" {
			t.Errorf("burst %d: the diagnosis after the root fired was %s, want root (order %v)", burst, order[2], order)
		}
		close(g.diag.gate)
		res := <-done
		if res.err != nil {
			t.Fatal(res.err)
		}
		if n := g.diag.startedCount(); n >= burst+1 || len(res.r.Held) == 0 {
			t.Errorf("burst %d: diagnosed %d, held %v: the pending symptom incidents were not held", burst, n, res.r.Held)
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
