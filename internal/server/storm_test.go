package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/cascade"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/deadletter"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
	"github.com/MIERAI/remedy-platform/internal/store"
)

// The alert storm (A5 intake design v0.1 §3; step 1): a scripted storm through the real intake (the alert scanner
// over a fake Prometheus, the Alertmanager webhook handler, the mapping presets) into the loop over a real SQLite
// store, with a fake clock and a counting fake diagnoser. It records today's baseline — how many incidents, how many
// model calls, when the root cause is first diagnosed, what became of every input alert — and pins it: the later
// steps (dead letters, re-flap merge, storm batching) change these numbers on purpose, behind their switches.
//
// Default storm (scale 1): 200 alerts within 60 s on 20 caller workloads in 3 namespaces —
//   - 1 root cause: the database crash-loops (KubePodCrashLooping, ns-a), firing at 15 s
//   - 20 callers × 3 service-level alerts from the scanner (slo-platform burn alerts: availability, latency, probe),
//     plus a second burn-window series of each availability SLO (20) — the scanner keeps the earliest
//   - 10 of the probe alerts flap: cleared every 40 s for 10 s, then firing again (the re-fire at 50 s is in the 200;
//     they keep flapping until the storm clears)
//   - pushes (Alertmanager webhook): 20 callers × RED error ratio + latency, 10 × traffic drop; 5 of them pushed 4
//     more times (duplicate deliveries); 32 alerts no rule maps + 1 Watchdog; 2 pushes that are not JSON
//   - 4 failing batch owners (KubeJobFailuresRepeated, ns-c): 3 whose diagnosis always errors, 1 whose diagnosis panics
//
// Everything clears at 10 min (the scanner stops reporting; Alertmanager pushes resolved notices); the loop runs a pass
// every 10 s until 15 min. Scale 10 (-short skips it): ≈2000 alerts on 200 callers, same shape.

const (
	stormRound   = 10 * time.Second
	stormClear   = 600 * time.Second
	stormHorizon = 900 * time.Second
	stormWindow  = 60 * time.Second // the storm's own inputs start within this
	// after the storm: each caller's availability alert (scanner) and RED error ratio (push) fire once more, a new
	// occurrence, from 12 to 14 min
	stormRefire    = 720 * time.Second
	stormRefireEnd = 840 * time.Second
)

var stormNS = []string{"ns-a", "ns-b", "ns-c"}

type span struct{ from, to time.Duration } // [from, to) after the storm's start

// stormSeries: one ALERTS series of the fake Prometheus and when it fires.
type stormSeries struct {
	labels map[string]string
	on     []span
}

// stormPush: one webhook delivery.
type stormPush struct {
	at     time.Duration
	body   []byte
	inputs []int // indexes into the storm's inputs (unparseable: one input for the whole body)
	clears []int // inputs whose alert this delivery resolves
}

// stormInput: one input alert (a firing occurrence from the scanner, one alert of a push, an unparseable push).
type stormInput struct {
	route    string // scanner | push | push-unparseable
	labels   map[string]string
	start    time.Duration
	arrive   time.Duration // the pass that first sees it
	mapped   bool
	sym      contract.Symptom
	fate     string
	incident string
}

type stormScript struct {
	series []stormSeries
	pushes []stormPush
	inputs []stormInput
	errs   map[string]bool // owner names whose diagnosis errors
	panics map[string]bool // owner names whose diagnosis panics
	l0     map[string]bool // workload names whose diagnosis is L0 (nothing to fix)
	mapper *intake.Mapper
}

func stormMapper(t testing.TB) *intake.Mapper {
	m, err := intake.NewMapper(intake.MappingConfig{Presets: []string{"ignore-meta", "slo-platform", "service-red", "kube-prometheus"}})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func roundUp(d time.Duration) time.Duration {
	if r := d % stormRound; r != 0 {
		return d + stormRound - r
	}
	return d
}

// newStormScript: the storm at scale k (1 = 200 alerts). l0Flaps: the re-flap variant (A5 step 4) — 3 × k more
// workloads of ns-b whose pods flap not-ready (40 s cycles, 10 s clear, like the probes) and whose diagnosis is
// "nothing to fix" (L0): the incident ends no-fix when the alert clears, so every re-fire is a new incident and a new
// diagnosis (the probes' re-fires are correlated already).
func newStormScript(t testing.TB, k int, l0Flaps ...bool) *stormScript {
	sc := &stormScript{errs: map[string]bool{}, panics: map[string]bool{}, l0: map[string]bool{}, mapper: stormMapper(t)}
	scan := func(labels map[string]string, on ...span) {
		sc.series = append(sc.series, stormSeries{labels: labels, on: on})
		for _, sp := range on {
			if sp.from < stormHorizon {
				in := stormInput{route: "scanner", labels: labels, start: sp.from, arrive: roundUp(sp.from)}
				if in.arrive >= sp.to {
					in.fate = fateUnseen // fired and cleared between two scans
				}
				sc.inputs = append(sc.inputs, in)
			}
		}
	}
	whole := func(from time.Duration) span { return span{from, stormClear} }

	// the root cause and the failing batch owners
	scan(map[string]string{"alertname": "KubePodCrashLooping", "namespace": "ns-a", "pod": "db-7c9d8f6b5d-x2k4p"}, whole(15*time.Second))
	for i := range 4 * k {
		owner := fmt.Sprintf("batch-e%02d", i)
		if i >= 3*k {
			owner = fmt.Sprintf("batch-p%02d", i-3*k)
			sc.panics[owner] = true
		} else {
			sc.errs[owner] = true
		}
		scan(map[string]string{"alertname": "KubeJobFailuresRepeated", "namespace": "ns-c", "owner_name": owner}, whole(10*time.Second))
	}

	if len(l0Flaps) > 0 && l0Flaps[0] {
		for i := range 3 * k {
			w := fmt.Sprintf("edge%02d", i)
			sc.l0[w] = true
			on := []span{{5 * time.Second, 40 * time.Second}}
			for f := 50 * time.Second; f < stormClear; f += 40 * time.Second {
				on = append(on, span{f, min(f+30*time.Second, stormClear)})
			}
			scan(map[string]string{"alertname": "KubePodNotReady", "namespace": "ns-b", "pod": w + "-5f6d7c8b9a-k2j4m"}, on...)
		}
	}

	// the callers' burn alerts (scanner) and RED alerts (push)
	n := 20 * k
	pushAt := map[time.Duration][]map[string]string{} // push time → alerts (labels + startsAt in "startsAt")
	for i := range n {
		w, ns := fmt.Sprintf("c%03d", i), stormNS[i%3]
		base := time.Duration(i) * stormWindow / time.Duration(n)
		burn := func(slo string, extra map[string]string) map[string]string {
			l := map[string]string{"alertname": "ErrorBudgetBurn", "namespace": ns, "workload": w, "slo": w + "-" + slo}
			for k, v := range extra {
				l[k] = v
			}
			return l
		}
		scan(burn("availability", map[string]string{"long": "1h"}), whole(base), span{stormRefire, stormRefireEnd})
		scan(burn("availability", map[string]string{"long": "6h"}), whole(base+2500*time.Millisecond))
		scan(burn("latency", nil), whole(base+time.Second))
		probe := burn("probe", map[string]string{"slo_probe": "http"})
		if i < 10*k { // flapping: firing, cleared every 40 s for 10 s, firing again
			on := []span{{base + 2*time.Second, 40 * time.Second}}
			for f := 50 * time.Second; f < stormClear; f += 40 * time.Second {
				on = append(on, span{f, min(f+30*time.Second, stormClear)})
			}
			scan(probe, on...)
		} else {
			scan(probe, whole(base+2*time.Second))
		}
		at := (base/(5*time.Second) + 1) * 5 * time.Second
		red := func(alert string) map[string]string {
			return map[string]string{"alertname": alert, "namespace": ns, "service": w, "startsAt": fmt.Sprint(base)}
		}
		pushAt[at] = append(pushAt[at], red("RemedyServiceErrorRatio"), red("RemedyServiceLatencyHigh"))
		if i < 10*k {
			pushAt[at] = append(pushAt[at], red("RemedyServiceTrafficDrop"))
		}
		if i < 5*k { // Alertmanager delivers it 4 more times (group re-sends): same alert, same start
			for r := range 4 {
				d := at + time.Duration(r+1)*5*time.Second
				pushAt[d] = append(pushAt[d], red("RemedyServiceErrorRatio"))
			}
		}
	}
	// alerts no rule maps (and the dead man's switch the meta preset ignores)
	for i := range 33 * k {
		at := time.Duration(i%12+1) * 5 * time.Second
		l := map[string]string{"alertname": "AppQueueSlow", "namespace": stormNS[i%3], "queue": fmt.Sprintf("q%03d", i), "startsAt": fmt.Sprint(at - time.Second)}
		if i == 0 {
			l = map[string]string{"alertname": "Watchdog", "startsAt": fmt.Sprint(at - time.Second)}
		}
		pushAt[at] = append(pushAt[at], l)
	}
	times := make([]time.Duration, 0, len(pushAt))
	for at := range pushAt {
		times = append(times, at)
	}
	sort.Slice(times, func(a, b int) bool { return times[a] < times[b] })
	for _, at := range times {
		p := stormPush{at: at}
		var alerts []intake.AlertmanagerAlert
		for _, l := range pushAt[at] {
			var start time.Duration
			fmt.Sscan(l["startsAt"], &start)
			labels := map[string]string{}
			for k, v := range l {
				if k != "startsAt" {
					labels[k] = v
				}
			}
			p.inputs = append(p.inputs, len(sc.inputs))
			sc.inputs = append(sc.inputs, stormInput{route: "push", labels: labels, start: start, arrive: roundUp(at)})
			alerts = append(alerts, intake.AlertmanagerAlert{Status: "firing", Labels: labels, StartsAt: t0.Add(start)})
		}
		p.body, _ = json.Marshal(intake.AlertmanagerPayload{Version: "4", Status: "firing", Alerts: alerts})
		sc.pushes = append(sc.pushes, p)
	}
	for i := range 2 * k {
		at := 30*time.Second + time.Duration(i%2)*15*time.Second
		sc.pushes = append(sc.pushes, stormPush{at: at, body: []byte(`{"version":"4","alerts":[{"labels":`), inputs: []int{len(sc.inputs)}})
		sc.inputs = append(sc.inputs, stormInput{route: "push-unparseable", start: at, arrive: roundUp(at)})
	}
	sort.SliceStable(sc.pushes, func(a, b int) bool { return sc.pushes[a].at < sc.pushes[b].at })

	// the storm clears: Alertmanager's resolved notices for every pushed alert it maps (not counted as inputs)
	var resolved []intake.AlertmanagerAlert
	var clears []int
	seen := map[string]bool{}
	for i := range sc.inputs {
		in := &sc.inputs[i]
		if in.labels == nil || in.mapped {
			continue
		}
		src := "prometheus-alerts"
		if in.route == "push" {
			src = "alertmanager"
		}
		in.sym, in.mapped = sc.mapper.Symptom(src, in.labels, nil, t0.Add(in.start), nil)
		if in.route == "push" && in.mapped && !seen[in.sym.ID] {
			seen[in.sym.ID] = true
			resolved = append(resolved, intake.AlertmanagerAlert{Status: "resolved", Labels: in.labels, StartsAt: t0.Add(in.start), EndsAt: t0.Add(stormClear)})
			clears = append(clears, i)
		}
	}
	body, _ := json.Marshal(intake.AlertmanagerPayload{Version: "4", Status: "resolved", Alerts: resolved})
	sc.pushes = append(sc.pushes, stormPush{at: stormClear, body: body, clears: clears})

	// the second occurrence of each caller's RED error ratio (push), and its resolved notice
	again, againEnd := stormPush{at: stormRefire}, stormPush{at: stormRefireEnd}
	var fire, end []intake.AlertmanagerAlert
	for i := range n {
		labels := map[string]string{"alertname": "RemedyServiceErrorRatio", "namespace": stormNS[i%3], "service": fmt.Sprintf("c%03d", i)}
		in := stormInput{route: "push", labels: labels, start: stormRefire, arrive: stormRefire}
		in.sym, in.mapped = sc.mapper.Symptom("alertmanager", labels, nil, t0.Add(stormRefire), nil)
		again.inputs = append(again.inputs, len(sc.inputs))
		againEnd.clears = append(againEnd.clears, len(sc.inputs))
		sc.inputs = append(sc.inputs, in)
		fire = append(fire, intake.AlertmanagerAlert{Status: "firing", Labels: labels, StartsAt: t0.Add(stormRefire)})
		end = append(end, intake.AlertmanagerAlert{Status: "resolved", Labels: labels, StartsAt: t0.Add(stormRefire), EndsAt: t0.Add(stormRefireEnd)})
	}
	again.body, _ = json.Marshal(intake.AlertmanagerPayload{Version: "4", Status: "firing", Alerts: fire})
	againEnd.body, _ = json.Marshal(intake.AlertmanagerPayload{Version: "4", Status: "resolved", Alerts: end})
	sc.pushes = append(sc.pushes, again, againEnd)
	return sc
}

// firingAt: the series firing at d.
func (sc *stormScript) firingAt(d time.Duration) []stormSeries {
	var out []stormSeries
	for _, s := range sc.series {
		for _, sp := range s.on {
			if d >= sp.from && d < sp.to {
				out = append(out, stormSeries{labels: s.labels, on: []span{sp}})
				break
			}
		}
	}
	return out
}

// firingWithin: the series firing at some time in (from, to].
func (sc *stormScript) firingWithin(from, to time.Duration) []stormSeries {
	var out []stormSeries
	for _, s := range sc.series {
		for _, sp := range s.on {
			if sp.from <= to && sp.to > from {
				out = append(out, stormSeries{labels: s.labels, on: []span{sp}})
				break
			}
		}
	}
	return out
}

// stormProm: ALERTS / ALERTS_FOR_STATE of the script at the queried time, and max_over_time(ALERTS{…}[<n>ms]) (the
// alerts firing at any time in the window; dead_letter's unseen count). Counts the queries.
type stormProm struct {
	sc      *stormScript
	mu      sync.Mutex
	queries int
}

func (p *stormProm) Vector(_ context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	p.mu.Lock()
	p.queries++
	p.mu.Unlock()
	forState := strings.HasPrefix(expr, "ALERTS_FOR_STATE")
	series := p.sc.firingAt(at.Sub(t0))
	if strings.HasPrefix(expr, "max_over_time(") {
		var ms int64
		fmt.Sscanf(expr[strings.LastIndexByte(expr, '[')+1:], "%dms", &ms)
		series = p.sc.firingWithin(at.Sub(t0)-time.Duration(ms)*time.Millisecond, at.Sub(t0))
	}
	var out []prometheus.Sample
	for _, s := range series {
		ls := map[string]string{"__name__": "ALERTS", "alertstate": "firing"}
		v := 1.0
		if forState {
			ls = map[string]string{"__name__": "ALERTS_FOR_STATE"}
			v = float64(t0.Add(s.on[0].from).Unix())
		}
		for k, x := range s.labels {
			ls[k] = x
		}
		out = append(out, prometheus.Sample{Labels: ls, Value: v, At: at})
	}
	return out, nil
}

// stormDiag: counts every call (= one model run); the root gets a landable fix, a caller "the dependency fails" with
// the cause in the database and no fix of its own; the failing owners error / panic every time.
type stormDiag struct {
	mu        sync.Mutex
	clock     *clock
	sc        *stormScript
	calls     int
	byOwner   map[string]int
	rootAt    time.Time
	rootIndex int
}

func (d *stormDiag) Diagnose(_ context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	name := s.Target.Name
	d.mu.Lock()
	d.calls++
	d.byOwner[name]++
	root := s.Kind == intake.KindCrashLoop && name == "db"
	if root && d.rootAt.IsZero() {
		d.rootAt, d.rootIndex = d.clock.now(), d.calls
	}
	d.mu.Unlock()
	switch {
	case d.sc.errs[name]:
		return contract.Diagnosis{}, errors.New("model: upstream error")
	case d.sc.panics[name]:
		panic("diagnoser plugin bug")
	case d.sc.l0[name]:
		return contract.Diagnosis{Schema: contract.SchemaDiagnosis, Symptom: s.ID, By: "ai",
			Conclusion: &contract.Conclusion{Category: "transient", Layer: contract.L0NoFix, Confidence: 0.8}}, nil
	case root:
		return contract.Diagnosis{Schema: contract.SchemaDiagnosis, Symptom: s.ID, By: "ai",
			Conclusion: &contract.Conclusion{Category: "resource_limit_misconfiguration", Layer: contract.L1Config, Confidence: 0.9},
			Fix:        &contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "1Gi"}},
			Verify:     &contract.VerifySpec{Source: "prometheus", Query: "up", Expect: ">= 1", Within: "1h", Hold: "5m"}}, nil
	}
	return contract.Diagnosis{Schema: contract.SchemaDiagnosis, Symptom: s.ID, By: "ai",
		Target:     &contract.Target{Kind: "k8s-workload", Namespace: "ns-a", Name: "db"},
		Conclusion: &contract.Conclusion{Category: "dependency_failure", Layer: contract.L1Config, Confidence: 0.7}}, nil
}

// Input fates.
const (
	fateOpened      = "opened an incident"
	fateMergedOpen  = "merged: its incident was open"
	fateMergedRound = "merged: another series / delivery in the same pass opened it"
	fateSwallowed   = "swallowed: re-fire after its alert cleared, the old incident never closed"
	fateUnmapped    = "dropped: no rule maps it"
	fateUnparseable = "dropped: push not parseable (400)"
	fateUnseen      = "never seen: fired and cleared between two scans"
	// switch dead_letter on
	fateDeadLetter = "dead letter: push not parseable (400), written to the dead-letter file"
	fateCounted    = "counted: no rule maps it (metric + the round's top 10)"
	fateIgnored    = "dropped: an ignore rule (configured)"
	fateLost       = "lost: unaccounted"
)

// stormResult: the numbers the storm is measured by.
type stormResult struct {
	Inputs, InputsInWindow int
	Fates                  map[string]int // over all inputs
	FatesInWindow          map[string]int // over the storm's own inputs (arriving within 60 s)
	Incidents              int
	DupFingerprints        int // fingerprints with more than one incident
	DupIncidents           int // incidents beyond the first of their fingerprint
	States                 map[string]int
	DiagnoserCalls         int
	Correlated             int // incidents closed with a shared diagnosis (no model call)
	ClosedUnseen           int // incidents closed before a diagnosis (cleared / resolved by root)
	RootFirstAt            time.Duration
	RootCallIndex          int            // diagnoser calls up to and including the root's first
	FailingCalls           map[string]int // calls per failing owner (errors, panics)
	CallsOthers            int            // diagnoser calls for everything but the failing owners
	ReportErrors           int
	StillOpen              int // incidents not resolved / rejected after every alert cleared: open for deduplication
	Rounds                 int
	RoundMax, RoundMean    time.Duration
	HeapPeak               uint64
	// dead_letter on
	Letters          []intake.DeadLetter // the dead-letter file
	UnmappedMetric   int                 // sum of remedy_intake_unmapped_total
	RoundListed      int                 // sum of the counts the rounds' top-10 lines listed
	RoundLines       int                 // passes with a line of unmapped names
	RoundMaxNames    int                 // the most names one line listed
	LettersFileBytes int
	UnseenMetric     int // sum of remedy_intake_unseen_total
	UnseenListed     int // sum of the counts the rounds' unseen lines listed
	PromQueries      int // queries to the (fake) Prometheus over the whole run
	// intake.merge / intake.storm
	Reflaps      int            // incidents closed with a re-flap's borrowed diagnosis (no model call)
	L0Calls      int            // diagnoser calls for the flapping L0 workloads (re-flap variant)
	PRs          int            // PRs opened (the root's fix is the only landable one)
	PRsNotRoot   int            // PRs of any incident but the root (parked, correlated, re-flap: must be 0)
	StormPasses  int            // passes in a storm
	MaxWaiting   int            // most incidents waiting in one round
	StormLines   []string       // the operator's lines
	StormMetrics string         // /metrics of the storm at the end
	ByOwner      map[string]int // diagnoser calls per target name
}

// runStorm: maxFailures > 0 turns the incidents' dead letters on (dead_letter.max_failures).
func runStorm(t *testing.T, k int, deadLetter bool, maxFailures ...int) stormResult {
	t.Helper()
	r := stormRun{k: k, deadLetter: deadLetter}
	if len(maxFailures) > 0 {
		r.maxFailures = maxFailures[0]
	}
	return runStormWith(t, r)
}

// stormRun: one run's script and switches.
type stormRun struct {
	k           int
	deadLetter  bool
	maxFailures int
	l0Flaps     bool               // the re-flap variant of the script
	merge       *IntakeMergeConfig // intake.merge (nil = off)
	storm       *IntakeStormConfig // intake.storm (nil = off)
}

func runStormWith(t *testing.T, run stormRun) stormResult {
	t.Helper()
	k, deadLetter := run.k, run.deadLetter
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil))) // the panicking diagnoser logs a stack every pass
	t.Cleanup(func() { slog.SetDefault(prev) })

	sc := newStormScript(t, k, run.l0Flaps)
	clk := &clock{t: t0}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "storm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.Now = clk.now
	diag := &stormDiag{clock: clk, sc: sc, byOwner: map[string]int{}}
	forge := &fakeForge{prs: map[string]port.PR{}}
	var dl *intake.DeadLetters // switch dead_letter (intakedl.go)
	dlFile := filepath.Join(t.TempDir(), "dead-letters.jsonl")
	if deadLetter {
		dl = &intake.DeadLetters{File: dlFile, Now: clk.now}
	}
	prom := &stormProm{sc: sc}
	opts := Options{Cascade: CascadeConfig{}.options()} // PR mode, the config's defaults (hold + correlate, one worker)
	deps := Deps{Scanners: []intake.Scanner{&intake.Alerts{Q: prom, Mapper: sc.mapper, DeadLetters: dl}}, Diagnoser: diag,
		Store: st, Ledger: &unsafeLedger{}, Reporter: &nopReporter{}, Proposer: &fakeProposer{forge: forge}, Forge: forge,
		Verifier: verifierStub(), Now: clk.now, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	cfg := &Config{Intake: IntakeConfig{Merge: run.merge, Storm: run.storm}}
	var storm *cascade.Storm
	if p := cfg.batchingPolicy(opts); p != nil { // as Build wires it (storm.go)
		deps.Admission, storm = p, p.Storm
	}
	s, err := New(deps, opts)
	if err != nil {
		t.Fatal(err)
	}
	if run.maxFailures > 0 {
		s.d.DeadLetters = &deadletter.Policy{MaxFailures: run.maxFailures, Window: 2 * time.Hour}
	}
	hook := &intake.Webhook{Mapper: sc.mapper, Sink: s.Accept, DeadLetters: dl}
	if storm != nil {
		hook.Sink = s.AcceptMerged(storm)
	}

	ctx := context.Background()
	res := stormResult{Fates: map[string]int{}, FatesInWindow: map[string]int{}, States: map[string]int{}, FailingCalls: map[string]int{}}
	lastClear := map[string]time.Duration{} // fingerprint → the last pass its (scanner) alert was seen cleared
	wasFiring := map[string]bool{}
	claimed := map[string]bool{} // incident ids an input already opened
	next := 0                    // next push
	var total time.Duration
	for at := time.Duration(0); at <= stormHorizon; at += stormRound {
		clk.t = t0.Add(at)
		for ; next < len(sc.pushes) && sc.pushes[next].at <= at; next++ {
			p := sc.pushes[next]
			rec := httptest.NewRecorder()
			hook.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/alertmanager", bytes.NewReader(p.body)))
			if rec.Code == http.StatusBadRequest {
				for _, i := range p.inputs {
					sc.inputs[i].fate = fateUnparseable
					if deadLetter {
						sc.inputs[i].fate = fateDeadLetter
					}
				}
			} else if rec.Code != http.StatusOK {
				t.Fatalf("push at %s: %d %s", at, rec.Code, rec.Body)
			}
			for _, i := range p.clears {
				lastClear[sc.inputs[i].sym.Fingerprint] = at
			}
		}
		// the open incident of each input arriving now, as intake will see it
		var arriving []int
		pre := map[int]*port.Incident{}
		for i := range sc.inputs {
			in := &sc.inputs[i]
			if in.arrive != at || in.fate != "" {
				continue
			}
			switch {
			case in.mapped:
			case !deadLetter:
				in.fate = fateUnmapped
				continue
			case sc.mapper.Unmapped(in.labels):
				in.fate = fateCounted
				continue
			default:
				in.fate = fateIgnored
				continue
			}
			arriving = append(arriving, i)
			if pre[i], err = st.FindOpenByFingerprint(ctx, in.sym.Fingerprint); err != nil {
				t.Fatal(err)
			}
		}
		began := time.Now()
		r, err := s.Once(ctx)
		if err != nil {
			t.Fatalf("pass at %s: %v", at, err)
		}
		for _, nc := range dl.RoundUnseen() {
			res.UnseenListed += nc.Count
		}
		res.StormLines = append(res.StormLines, storm.Lines()...)
		if c, on := storm.Current(); on {
			res.StormPasses++
			res.MaxWaiting = max(res.MaxWaiting, c.Waiting)
		}
		if top := dl.Round(); len(top) > 0 {
			res.RoundLines++
			res.RoundMaxNames = max(res.RoundMaxNames, len(top))
			for _, nc := range top {
				res.RoundListed += nc.Count
			}
			if UnmappedLine(top) == "" {
				t.Fatal("no line for a round with unmapped alerts")
			}
		}
		el := time.Since(began)
		total += el
		res.RoundMax = max(res.RoundMax, el)
		res.Rounds++
		res.ReportErrors += len(r.Errors)
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		res.HeapPeak = max(res.HeapPeak, ms.HeapAlloc)
		for _, i := range arriving {
			in := &sc.inputs[i]
			id := incidentID(in.sym)
			got, err := st.GetIncident(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			switch p := pre[i]; {
			case got != nil && !claimed[id] && got.CreatedAt.Equal(clk.now()):
				in.fate, in.incident, claimed[id] = fateOpened, id, true
			case p != nil && lastClear[in.sym.Fingerprint] > p.Symptom.StartsAt.Sub(t0):
				in.fate, in.incident = fateSwallowed, p.ID
			case p != nil:
				in.fate, in.incident = fateMergedOpen, p.ID
			default:
				if o, _ := st.FindOpenByFingerprint(ctx, in.sym.Fingerprint); o != nil && o.CreatedAt.Equal(clk.now()) {
					in.fate, in.incident = fateMergedRound, o.ID
				} else {
					in.fate = fateLost
				}
			}
		}
		firing := map[string]bool{}
		for _, s := range sc.firingAt(at) {
			if sy, ok := sc.mapper.Symptom("prometheus-alerts", s.labels, nil, t0, nil); ok {
				firing[sy.Fingerprint] = true
			}
		}
		for fp := range wasFiring {
			if !firing[fp] {
				lastClear[fp] = at
			}
		}
		wasFiring = firing
	}
	res.RoundMean = total / time.Duration(res.Rounds)

	for _, in := range sc.inputs {
		if in.fate == "" {
			in.fate = fateLost
		}
		if in.fate == fateLost && testing.Verbose() {
			t.Logf("lost: %s %v start %s arrive %s", in.route, in.labels, in.start, in.arrive)
		}
		res.Inputs++
		res.Fates[in.fate]++
		if in.start < stormWindow {
			res.InputsInWindow++
			res.FatesInWindow[in.fate]++
		}
	}
	all, err := st.ListByState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	perFP := map[string]int{}
	for _, inc := range all {
		res.Incidents++
		res.States[inc.State]++
		perFP[inc.Symptom.Fingerprint]++
		if inc.State != StateResolved && inc.State != StateRejected {
			res.StillOpen++
		}
		if inc.PR != nil {
			res.PRs++
			if inc.Symptom.Target.Name != "db" || inc.Symptom.Kind != intake.KindCrashLoop {
				res.PRsNotRoot++
			}
		}
		if inc.Symptom.Annotations[cascade.AnnotationReflapOf] != "" {
			res.Reflaps++
		}
		switch {
		case inc.Diagnosis != nil && strings.HasPrefix(inc.Diagnosis.Source, "correlated:"):
			res.Correlated++
		case inc.Diagnosis == nil && inc.State == StateResolved:
			res.ClosedUnseen++
		}
	}
	for _, n := range perFP {
		if n > 1 {
			res.DupFingerprints++
			res.DupIncidents += n - 1
		}
	}
	if deadLetter {
		var m strings.Builder
		if err := dl.WriteMetrics(&m); err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(m.String(), "\n") {
			var n int
			fmt.Sscan(line[strings.LastIndexByte(line, ' ')+1:], &n)
			switch {
			case strings.HasPrefix(line, "remedy_intake_unmapped_total{"):
				res.UnmappedMetric += n
			case strings.HasPrefix(line, "remedy_intake_unseen_total{"):
				res.UnseenMetric += n
			}
		}
		raw, err := os.ReadFile(dlFile)
		if err != nil {
			t.Fatal(err)
		}
		res.LettersFileBytes = len(raw)
		for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
			var l intake.DeadLetter
			if err := json.Unmarshal(line, &l); err != nil {
				t.Fatal(err)
			}
			res.Letters = append(res.Letters, l)
		}
	}
	res.PromQueries = prom.queries
	for name := range sc.l0 {
		res.L0Calls += diag.byOwner[name]
	}
	if storm != nil {
		var m strings.Builder
		if err := storm.WriteMetrics(&m); err != nil {
			t.Fatal(err)
		}
		res.StormMetrics = m.String()
	}
	res.DiagnoserCalls = diag.calls
	res.ByOwner = diag.byOwner
	if !diag.rootAt.IsZero() {
		res.RootFirstAt, res.RootCallIndex = diag.rootAt.Sub(t0), diag.rootIndex
	}
	res.CallsOthers = diag.calls
	for name := range sc.errs {
		res.FailingCalls[name] = diag.byOwner[name]
		res.CallsOthers -= diag.byOwner[name]
	}
	for name := range sc.panics {
		res.FailingCalls[name] = diag.byOwner[name]
		res.CallsOthers -= diag.byOwner[name]
	}
	return res
}

func (r stormResult) log(t *testing.T) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "inputs %d (storm window %d)\n", r.Inputs, r.InputsInWindow)
	for _, f := range []string{fateOpened, fateMergedOpen, fateMergedRound, fateSwallowed, fateUnmapped, fateUnparseable, fateUnseen, fateDeadLetter, fateCounted, fateIgnored, fateLost} {
		fmt.Fprintf(&b, "  %-75s all %4d  window %4d\n", f, r.Fates[f], r.FatesInWindow[f])
	}
	fmt.Fprintf(&b, "incidents %d; fingerprints with >1 incident %d (extra incidents %d); states %v\n", r.Incidents, r.DupFingerprints, r.DupIncidents, r.States)
	fmt.Fprintf(&b, "diagnoser calls %d (all but the failing owners %d); correlated (no call) %d; closed without diagnosis %d\n", r.DiagnoserCalls, r.CallsOthers, r.Correlated, r.ClosedUnseen)
	fmt.Fprintf(&b, "still open after every alert cleared %d\n", r.StillOpen)
	fmt.Fprintf(&b, "root first diagnosed at +%s, diagnoser call #%d\n", r.RootFirstAt, r.RootCallIndex)
	fmt.Fprintf(&b, "failing owners' calls %v; report errors %d\n", r.FailingCalls, r.ReportErrors)
	if r.Letters != nil || r.UnmappedMetric > 0 {
		fmt.Fprintf(&b, "dead letters %d (file %d bytes); unmapped metric %d; round lines %d listing %d (most names %d); unseen metric %d (listed %d)\n",
			len(r.Letters), r.LettersFileBytes, r.UnmappedMetric, r.RoundLines, r.RoundListed, r.RoundMaxNames, r.UnseenMetric, r.UnseenListed)
	}
	if r.Reflaps > 0 || r.L0Calls > 0 || r.StormPasses > 0 || r.StormMetrics != "" {
		fmt.Fprintf(&b, "re-flaps %d; L0 flapping workloads' calls %d; PRs %d (not the root's %d); passes in a storm %d, most waiting %d\n",
			r.Reflaps, r.L0Calls, r.PRs, r.PRsNotRoot, r.StormPasses, r.MaxWaiting)
		for i, l := range r.StormLines { // the first three and the last
			if i < 3 || i == len(r.StormLines)-1 {
				fmt.Fprintf(&b, "  storm line %d/%d: %s\n", i+1, len(r.StormLines), l)
			}
		}
		for _, l := range strings.Split(strings.TrimSpace(r.StormMetrics), "\n") {
			if l != "" && !strings.HasPrefix(l, "#") {
				fmt.Fprintf(&b, "  metric: %s\n", l)
			}
		}
	}
	fmt.Fprintf(&b, "prometheus queries %d (%.2f a pass)\n", r.PromQueries, float64(r.PromQueries)/float64(r.Rounds))
	fmt.Fprintf(&b, "passes %d; pass wall time max %s mean %s; heap peak %.1f MB", r.Rounds, r.RoundMax, r.RoundMean, float64(r.HeapPeak)/(1<<20))
	t.Log("\n" + b.String())
}

// The default storm: today's baseline, pinned. A change of any number here is a change of intake behaviour: on
// purpose (a later step, behind its switch, with this test updated in the same PR) or a regression.
func TestStormBaseline(t *testing.T) {
	r := runStorm(t, 1, false)
	r.log(t)
	if r.InputsInWindow != 200 {
		t.Fatalf("the default storm has %d inputs within 60 s, want 200", r.InputsInWindow)
	}
	if r.Fates[fateLost] != 0 {
		t.Errorf("%d inputs unaccounted", r.Fates[fateLost])
	}
	// today's baseline (2026-12-16, main ce70c02). What it says:
	//   - gap 1 (retry forever): each failing owner is diagnosed in every pass (59 of them: 10 s … 590 s) until its alert
	//     clears — 236 of 268 diagnoser calls; nothing parks it, the incident does not count its failures
	//   - gap 2 (swallowed): 16 of the 40 second occurrences after the storm are dropped by an incident that ended
	//     report-only in the storm and never closed; 37 incidents are still open for deduplication after every alert
	//     cleared (36 report-only + the root's open PR)
	//   - gap 3 (silent drops): 33 unmapped alerts and 2 unparseable pushes leave no record
	//   - gap 5 (flapping): every re-fire of a flapping alert is a new incident (34 fingerprints with more than one)
	//   - order: the root fired at 15 s; 12 caller diagnoses ran before it (passes at 0 s and 10 s)
	checkBaseline(t, r, map[string]int{"unmapped": 33, "unparseable": 2})
}

// checkBaseline: the numbers that are the same with every switch of this suite; extra: the ones that are not.
func checkBaseline(t *testing.T, r stormResult, extra map[string]int) {
	t.Helper()
	want := map[string]int{
		"inputs": 370, "opened": 279, "merged-open": 23, "merged-round": 17, "swallowed": 16, "unseen": 0, "window-opened": 125,
		"incidents": 279, "dup-fingerprints": 34, "dup-incidents": 164,
		"report-only": 36, "pr-open": 1, "resolved": 242, "still-open": 37,
		"diagnoser-calls": 268, "calls-others": 32, "correlated": 140, "closed-unseen": 107,
		"root-first-at-s": 20, "root-call-index": 13, "report-errors": 236,
	}
	got := map[string]int{
		"inputs": r.Inputs, "opened": r.Fates[fateOpened], "merged-open": r.Fates[fateMergedOpen],
		"merged-round": r.Fates[fateMergedRound], "swallowed": r.Fates[fateSwallowed], "unmapped": r.Fates[fateUnmapped],
		"unparseable": r.Fates[fateUnparseable], "unseen": r.Fates[fateUnseen], "window-opened": r.FatesInWindow[fateOpened],
		"incidents": r.Incidents, "dup-fingerprints": r.DupFingerprints, "dup-incidents": r.DupIncidents,
		"report-only": r.States[StateReportOnly], "pr-open": r.States[StatePROpen], "resolved": r.States[StateResolved],
		"still-open": r.StillOpen, "diagnoser-calls": r.DiagnoserCalls, "calls-others": r.CallsOthers,
		"correlated": r.Correlated, "closed-unseen": r.ClosedUnseen, "root-first-at-s": int(r.RootFirstAt / time.Second),
		"root-call-index": r.RootCallIndex, "report-errors": r.ReportErrors,
		"counted": r.Fates[fateCounted], "dead-letter": r.Fates[fateDeadLetter], "ignored": r.Fates[fateIgnored],
	}
	for _, k := range []string{"unmapped", "unparseable", "counted", "dead-letter", "ignored"} {
		want[k] = extra[k]
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("baseline %s = %d, want %d", k, got[k], w)
		}
	}
	for name, n := range r.FailingCalls {
		if n != 59 {
			t.Errorf("failing owner %s diagnosed %d times, want 59 (every pass while its alert fires)", name, n)
		}
	}
	if len(r.FailingCalls) != 4 {
		t.Errorf("failing owners %v, want 4", r.FailingCalls)
	}
}

// Scale 10 (≈2000 alerts, 200 callers): memory and pass time; today's numbers are logged, only the accounting is
// asserted.
func TestStormLarge(t *testing.T) {
	if testing.Short() {
		t.Skip("large storm: -short")
	}
	off := runStorm(t, 10, false)
	off.log(t)
	r := runStorm(t, 10, true)
	r.log(t)
	if r.Fates[fateLost] != 0 || off.Fates[fateLost] != 0 {
		t.Errorf("inputs unaccounted: off %d, on %d", off.Fates[fateLost], r.Fates[fateLost])
	}
	// dead_letter on: the flaps that fired and cleared between two scans (6 at this scale) are counted now — exactly
	// those, none of the flaps a scan did see
	if r.Fates[fateUnseen] != 6 || r.UnseenMetric != 6 || r.UnseenListed != 6 {
		t.Errorf("unseen: fates %d, metric %d, listed %d; want 6", r.Fates[fateUnseen], r.UnseenMetric, r.UnseenListed)
	}
	// the cost: one more query per scan (the first scan has nothing to look back over)
	if extra := r.PromQueries - off.PromQueries; extra != off.Rounds-1 {
		t.Errorf("prometheus queries off %d, on %d: %d more, want one per scan after the first (%d)", off.PromQueries, r.PromQueries, extra, off.Rounds-1)
	}
	if r.Incidents != off.Incidents || r.DiagnoserCalls != off.DiagnoserCalls {
		t.Errorf("on changed the loop: incidents %d vs %d, diagnoser calls %d vs %d", r.Incidents, off.Incidents, r.DiagnoserCalls, off.DiagnoserCalls)
	}
}

// Scale 10 with every switch of the storm on (A5 steps 3–5: dead_letter with max_failures 5, intake.merge, intake.storm)
// against every switch off: memory bounded (< 200 MB), nothing lost, no PR but the root's, the root earlier in the
// diagnoser's order, diagnoser calls ≤ 30% of off. Skipped with -short, and with -race (two large runs: too slow).
func TestStormLargeAllSwitches(t *testing.T) {
	if testing.Short() || raceDetector {
		t.Skip("large storm: -short / -race")
	}
	off := runStorm(t, 10, false)
	all := runStormWith(t, stormRun{k: 10, deadLetter: true, maxFailures: 5, merge: &IntakeMergeConfig{}, storm: &IntakeStormConfig{}})
	all.log(t)
	if all.Fates[fateLost] != 0 || all.PRsNotRoot != 0 || all.HeapPeak > 200<<20 || all.RootCallIndex >= off.RootCallIndex ||
		10*all.DiagnoserCalls > 3*off.DiagnoserCalls {
		t.Errorf("all switches: lost %d, PRs not the root's %d, heap %d MB, root call #%d (off #%d), calls %d (off %d)", all.Fates[fateLost],
			all.PRsNotRoot, all.HeapPeak>>20, all.RootCallIndex, off.RootCallIndex, all.DiagnoserCalls, off.DiagnoserCalls)
	}
}

// Switch dead_letter on (A5 step 2): the 2 unparseable pushes are in the dead-letter file (metadata and a redacted
// excerpt, not the body), the 32 unmapped alerts are counted and listed (the Watchdog is dropped by its ignore rule, on
// purpose); nothing else changes — every other number is the baseline. What still leaves no record: the 16 swallowed
// re-fires (gap 2, a later step).
func TestStormDeadLetters(t *testing.T) {
	r := runStorm(t, 1, true)
	r.log(t)
	checkBaseline(t, r, map[string]int{"counted": 32, "dead-letter": 2, "ignored": 1})
	if len(r.Letters) != 2 {
		t.Fatalf("dead letters %+v, want 2", r.Letters)
	}
	for _, l := range r.Letters {
		if l.Reason != intake.ReasonUnparseable || l.Length == 0 || len(l.Excerpt) > intake.ExcerptMax || l.At.IsZero() {
			t.Errorf("dead letter %+v", l)
		}
	}
	if r.UnseenMetric != 0 || r.UnseenListed != 0 {
		t.Errorf("unseen counted %d (listed %d): every flap of the default storm is seen by a scan, want 0", r.UnseenMetric, r.UnseenListed)
	}
	if r.UnmappedMetric != 32 || r.RoundListed != 32 || r.RoundMaxNames > 10 || r.RoundLines == 0 {
		t.Errorf("unmapped: metric %d, listed %d in %d lines (most names %d); want 32, 32, ≤ 10 names a line",
			r.UnmappedMetric, r.RoundListed, r.RoundLines, r.RoundMaxNames)
	}
}

// Switch dead_letter.max_failures (A5 step 3) on, max 5: the 4 failing batch owners (3 erroring, 1 panicking) are
// diagnosed 5 times each and parked, instead of in every pass while their alert fires (59). A side effect, pinned:
// the owners are root candidates (job failed) of ns-c, and while they stayed open / diagnosing they held ns-c's
// service-level incidents until their alerts cleared (closed without a diagnosis); parked, they hold nothing, so those
// incidents are admitted and share a lead's diagnosis (correlated, no model call) — 268 → 50 diagnoser calls, report
// errors 236 → 20 (the 20 failures counted), and 3 fewer re-fires swallowed (the released ones closed when cleared).
func TestStormParksFailingIncidents(t *testing.T) {
	r := runStorm(t, 1, true, 5)
	r.log(t)
	if len(r.FailingCalls) != 4 {
		t.Fatalf("failing owners %v, want 4", r.FailingCalls)
	}
	for name, n := range r.FailingCalls {
		if n != 5 {
			t.Errorf("failing owner %s diagnosed %d times, want 5 (then parked)", name, n)
		}
	}
	got := map[string]int{"lost": r.Fates[fateLost], "calls": r.DiagnoserCalls, "report-errors": r.ReportErrors,
		"correlated": r.Correlated, "closed-unseen": r.ClosedUnseen, "swallowed": r.Fates[fateSwallowed],
		"incidents": r.Incidents, "still-open": r.StillOpen, "root-call-index": r.RootCallIndex, "pr-open": r.States[StatePROpen]}
	want := map[string]int{"lost": 0, "calls": 50, "report-errors": 20, "correlated": 202, "closed-unseen": 50, "swallowed": 13,
		"incidents": 282, "still-open": 30, "root-call-index": 13, "pr-open": 1}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %d, want %d", k, got[k], w)
		}
	}
}

// Switch intake.merge (A5 step 4), on the re-flap variant: 3 workloads whose pods flap not-ready with a "nothing to
// fix" (L0) diagnosis — off, every re-fire is a new incident and a new diagnosis (15 each: 45 calls); on, each workload
// is diagnosed once and its re-fires borrow that diagnosis (no call, report only, closed when cleared). On the default
// storm the switch changes no count but who shares: the probes' re-fires borrow from their own previous incident
// instead of the workload's lead (83 re-flaps, still 140 shared diagnoses, still 268 calls).
func TestStormReflapMerge(t *testing.T) {
	off := runStormWith(t, stormRun{k: 1, l0Flaps: true})
	on := runStormWith(t, stormRun{k: 1, l0Flaps: true, merge: &IntakeMergeConfig{}})
	off.log(t)
	on.log(t)
	got := map[string]int{"off-l0-calls": off.L0Calls, "on-l0-calls": on.L0Calls, "off-calls": off.DiagnoserCalls, "on-calls": on.DiagnoserCalls,
		"on-reflaps": on.Reflaps, "off-lost": off.Fates[fateLost], "on-lost": on.Fates[fateLost], "on-prs-not-root": on.PRsNotRoot, "on-prs": on.PRs,
		"on-root-call-index": on.RootCallIndex}
	want := map[string]int{"off-l0-calls": 45, "on-l0-calls": 3, "off-calls": 314, "on-calls": 270,
		"on-reflaps": 123, "off-lost": 0, "on-lost": 0, "on-prs-not-root": 0, "on-prs": 1, "on-root-call-index": 15}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %d, want %d", k, got[k], w)
		}
	}
	def := runStormWith(t, stormRun{k: 1, merge: &IntakeMergeConfig{}})
	checkBaseline(t, def, map[string]int{"unmapped": 33, "unparseable": 2})
	if def.Reflaps != 83 {
		t.Errorf("default storm: re-flaps %d, want 83", def.Reflaps)
	}
}

// Switch intake.storm (A5 step 5) on the default storm, defaults (threshold 20 within 2m, collect 30s, 10 a round):
// the storm starts at the second pass (27 incidents); new incidents wait 30 s, the first tries go before the failing
// owners' retries, so the root is the 7th diagnoser call instead of the 13th (6 downstream diagnoses before it instead
// of 12; in the fake clock it is diagnosed at +50 s instead of +20 s: the collect delay — with real diagnoses of a minute
// each, 6 calls ahead instead of 12 is the earlier root). 10 repeated webhook deliveries are merged in the inbox. The
// cost, pinned: 259 calls (268 off): the failing owners lose 3 passes each to the collect delay (−12), and 3 ns-a
// callers' push incidents that waited past the root's opening are held by it until the hold timeout and then diagnosed
// although their alert was resolved meanwhile (+3; a push "resolved" does not close an undiagnosed incident — gap 4 of
// the A5 design, not this switch's).
func TestStormBatching(t *testing.T) {
	r := runStormWith(t, stormRun{k: 1, storm: &IntakeStormConfig{}})
	r.log(t)
	got := map[string]int{"lost": r.Fates[fateLost], "calls": r.DiagnoserCalls, "calls-others": r.CallsOthers, "root-call-index": r.RootCallIndex,
		"root-first-at-s": int(r.RootFirstAt / time.Second), "prs": r.PRs, "prs-not-root": r.PRsNotRoot, "incidents": r.Incidents,
		"max-waiting": r.MaxWaiting, "storm-passes": r.StormPasses}
	want := map[string]int{"lost": 0, "calls": 259, "calls-others": 35, "root-call-index": 7, "root-first-at-s": 50, "prs": 1, "prs-not-root": 0,
		"incidents": 279, "max-waiting": 9, "storm-passes": 90}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %d, want %d", k, got[k], w)
		}
	}
	for _, m := range []string{"remedy_intake_storm 1\n", "remedy_intake_storms_total 1\n", "remedy_intake_inbox_merged_total 10\n"} {
		if !strings.Contains(r.StormMetrics, m) {
			t.Errorf("metrics lack %q:\n%s", m, r.StormMetrics)
		}
	}
	if len(r.StormLines) != r.StormPasses || !strings.Contains(r.StormLines[0], "2026-12-15T10:00:10Z") {
		t.Errorf("storm lines %d for %d passes in a storm; first %q", len(r.StormLines), r.StormPasses, r.StormLines[0])
	}
}

// Every switch of the storm on (dead_letter with max_failures 5, intake.merge, intake.storm) against every switch off,
// on the re-flap variant — the A5 design's pass criteria (§3): nothing lost; no PR but the root's (parked, shared and
// re-flap incidents never propose); diagnoser calls ≤ 30% of off (55 of 314: 18%); the failing owners parked after 5
// calls; the flapping L0 workloads diagnosed no more than once each; the root earlier in the diagnoser's order.
func TestStormAllSwitches(t *testing.T) {
	off := runStormWith(t, stormRun{k: 1, l0Flaps: true})
	on := runStormWith(t, stormRun{k: 1, l0Flaps: true, deadLetter: true, maxFailures: 5, merge: &IntakeMergeConfig{}, storm: &IntakeStormConfig{}})
	on.log(t)
	if on.Fates[fateLost] != 0 || on.PRsNotRoot != 0 || on.PRs != 1 {
		t.Errorf("lost %d, PRs %d (not the root's %d)", on.Fates[fateLost], on.PRs, on.PRsNotRoot)
	}
	if on.DiagnoserCalls != 55 || off.DiagnoserCalls != 314 || 10*on.DiagnoserCalls > 3*off.DiagnoserCalls {
		t.Errorf("diagnoser calls on %d, off %d; want 55 and 314 (≤ 30%%)", on.DiagnoserCalls, off.DiagnoserCalls)
	}
	for name, n := range on.FailingCalls {
		if n != 5 {
			t.Errorf("failing owner %s diagnosed %d times, want 5", name, n)
		}
	}
	if on.L0Calls > 3 {
		t.Errorf("flapping L0 workloads diagnosed %d times, want ≤ 3", on.L0Calls)
	}
	if on.RootCallIndex != 6 || off.RootCallIndex != 15 {
		t.Errorf("root call index on %d, off %d; want 6, 15", on.RootCallIndex, off.RootCallIndex)
	}
}
