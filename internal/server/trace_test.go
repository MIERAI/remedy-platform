package server

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/peerdiff"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/deploc"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/diffdx"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/trace"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

// replayClean: replays dir under c and fails on any difference; returns the results.
func replayClean(t *testing.T, c *Config, dir string, want int) []ReplayResult {
	t.Helper()
	attempts, err := trace.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := Replay(context.Background(), c, attempts)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != want {
		t.Fatalf("%d attempts replayed, want %d", len(rs), want)
	}
	for _, r := range rs {
		if r.Skipped != "" {
			t.Errorf("%s #%d skipped: %s", r.Incident, r.Attempt, r.Skipped)
		}
		for _, d := range r.Diffs {
			t.Errorf("%s #%d: %s", r.Incident, r.Attempt, d)
		}
	}
	return rs
}

// tracedHarness: the rule-engine harness with the same wrapping Build does when trace.enabled.
func tracedHarness(t *testing.T, opts Options) (*harness, *Config, string) {
	t.Helper()
	h := newHarness(t, opts)
	dir := t.TempDir()
	tr := &trace.Tracer{Dir: dir}
	cfg := &Config{Rules: []string{"../../rules"}}
	d := h.s.d
	d.Store = h.store
	d.Diagnoser = cfg.traceDiagnoser(tr, d.Diagnoser.(*diagnose.Engine), nil)
	d.Context = tr.Contexts(d.Context)
	d.Proposer = traceProposer(tr, d.Proposer)
	d.Trace = tr
	if opts.ReportOnly {
		d.Reporter = &nopReporter{}
	}
	var err error
	if h.s, err = New(d, opts); err != nil {
		t.Fatal(err)
	}
	return h, cfg, dir
}

// Rules, PR mode: a rule with a fix → diagnosed → proposed. The trace holds every step; the replay (no sources, no
// context providers) gives the same diagnosis and decision; the propose record is kept.
func TestTraceReplayRules(t *testing.T) {
	h, cfg, dir := tracedHarness(t, Options{})
	h.fire("FactoryHotKeySkew")
	h.once(t)
	if inc := h.only(t); inc.State != StatePROpen || inc.Diagnosis.Rule != "hotspot-row-lock" {
		t.Fatalf("live: %s %+v", inc.State, inc.Diagnosis)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("trace files %v", files)
	}
	evs, err := trace.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, e := range evs {
		kinds[e.Kind]++
	}
	for _, k := range []string{trace.KindBegin, trace.KindContext, trace.KindQuery, trace.KindDiagnoser, trace.KindDecision, trace.KindPropose} {
		if kinds[k] == 0 {
			t.Errorf("no %s event: %v", k, kinds)
		}
	}
	h.prom.values = nil // nothing live answers the replay
	rs := replayClean(t, cfg, dir, 1)
	if len(rs[0].Proposed) != 1 {
		t.Errorf("propose record %v", rs[0].Proposed)
	}

	// a deliberate behaviour change (the rule now concludes another category) is a difference
	rules := t.TempDir()
	src, err := os.ReadDir("../../rules")
	if err != nil {
		t.Fatal(err)
	}
	changed := false
	for _, f := range src {
		b, err := os.ReadFile(filepath.Join("../../rules", f.Name()))
		if err != nil || f.IsDir() {
			continue
		}
		s := string(b)
		if strings.Contains(s, "id: hotspot-row-lock") {
			s = strings.Replace(s, "category: hotspot\n", "category: lock_contention\n", 1)
			changed = strings.Contains(s, "lock_contention")
		}
		if err := os.WriteFile(filepath.Join(rules, f.Name()), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if !changed {
		t.Fatal("test setup: the rule's category was not found")
	}
	attempts, _ := trace.Load(dir)
	rs, err = Replay(context.Background(), &Config{Rules: []string{rules}}, attempts)
	if err != nil {
		t.Fatal(err)
	}
	if ReplayClean(rs) {
		t.Fatal("a changed rule replayed without a difference")
	}
	found := false
	for _, d := range rs[0].Diffs {
		if d.Where == "decision" && strings.Contains(d.Field, "conclusion.category") {
			found = true
		}
	}
	if !found {
		t.Errorf("diffs do not name the category: %v", rs[0].Diffs)
	}
}

// Report-only mode, rules: the decision is report-only, and replays the same.
func TestTraceReplayReportOnly(t *testing.T) {
	h, cfg, dir := tracedHarness(t, Options{ReportOnly: true})
	h.fire("FactoryHotKeySkew")
	h.once(t)
	if inc := h.only(t); inc.State != StateReportOnly {
		t.Fatalf("live: %s", inc.State)
	}
	attempts, _ := trace.Load(dir)
	if d := attempts[0].Decision(); d == nil || d.State != StateReportOnly || d.Verdict == nil || d.Verdict.Rule != "hotspot-row-lock" {
		t.Fatalf("decision %+v", d)
	}
	replayClean(t, cfg, dir, 1)
}

// labelsBy: a context provider that sets fixed target labels / annotations per symptom id.
type labelsBy map[string]contract.Symptom

func (l labelsBy) Enrich(_ context.Context, s *contract.Symptom) error {
	x, ok := l[s.ID]
	if !ok {
		return nil
	}
	lb := map[string]string{}
	for k, v := range s.Target.Labels {
		lb[k] = v
	}
	for k, v := range x.Target.Labels {
		lb[k] = v
	}
	s.Target.Labels = lb
	an := map[string]string{}
	for k, v := range s.Annotations {
		an[k] = v
	}
	for k, v := range x.Annotations {
		an[k] = v
	}
	s.Annotations = an
	if x.Target.Kind != "" {
		s.Target.Kind = x.Target.Kind
	}
	return nil
}

// The model-free stages (differential trees, peer diff, dependency localization), each concluding on its own incident;
// a stage that abstains is recorded as such. Record → replay is identical; turning a stage off is a difference.
func TestTraceReplayModelFreeStages(t *testing.T) {
	rules, _ := filepath.Abs("../../rules")
	body := "sources: {prometheus: {type: prometheus, url: 'http://x'}}\nrules: [" + rules + "]\n" +
		"kube_state: {kubeconfig: /k}\nworkload_spec: true\nvocab: v0.2\npeer_diff: {enabled: true}\ndifferential: {enabled: true}\ndep_localization: {}\n"
	c, err := loadYAML(t, body)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(c.modelFreeStages()); n != 3 || len(c.modelFreeStageNames()) != 3 {
		t.Fatalf("%d stages", n)
	}
	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	sym := func(id string) contract.Symptom {
		return contract.Symptom{Schema: contract.SchemaSymptom, ID: id, Fingerprint: "fp-" + id, Kind: "custom", Source: "manual", StartsAt: at,
			Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "api"}}
	}
	ctxs := labelsBy{
		"dx": {Target: contract.Target{Kind: "Node", Labels: map[string]string{}}, Annotations: map[string]string{
			diffdx.NodeComponentsAnnotation: "NOT RUNNING: kubelet on node w2 — Active: inactive (dead)"}},
		"peer": {Target: contract.Target{Labels: map[string]string{peerdiff.LabelResult: "decisive", peerdiff.LabelKind: "env",
			peerdiff.LabelObject: "Deployment/api", peerdiff.LabelDeclared: "good", peerdiff.LabelAction: "resync",
			peerdiff.LabelWhere: "startup_config", peerdiff.LabelBad: "1", peerdiff.LabelGood: "1"}}},
		"dep": {Target: contract.Target{Labels: map[string]string{deploc.LabelVerdict: deploc.VerdictSuspect, deploc.LabelSuspect: "StatefulSet/postgres",
			deploc.LabelSignals: "image_pull", deploc.LabelPath: "api>postgres"}}},
	}
	dir := t.TempDir()
	tr := &trace.Tracer{Dir: dir}
	srcs := Sources{"prometheus": &promFake{values: map[string]*float64{}}}
	eng, err := ruleEngine(c, srcs)
	if err != nil {
		t.Fatal(err)
	}
	store := newStore()
	forge := &fakeForge{prs: map[string]port.PR{}}
	srv, err := New(Deps{Context: tr.Contexts([]port.ContextProvider{ctxs}), Diagnoser: c.traceDiagnoser(tr, eng, nil), Store: store, Trace: tr,
		Proposer: traceProposer(tr, &fakeProposer{forge: forge}), Forge: forge, Verifier: &verify.Verifier{Sources: srcs, Hold: verify.NewMemHold()},
		Now: func() time.Time { return at.Add(2 * time.Minute) }}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Accept(context.Background(), []contract.Symptom{sym("dx"), sym("peer"), sym("dep")}); err != nil {
		t.Fatal(err)
	}
	r, err := srv.Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Errors) > 0 {
		t.Fatalf("errors %v", r.Errors)
	}
	attempts, err := trace.Load(dir)
	if err != nil || len(attempts) != 3 {
		t.Fatalf("%d attempts, %v", len(attempts), err)
	}
	concluded := map[string]bool{}
	for _, a := range attempts {
		for _, e := range a.Of(trace.KindStage) {
			if e.Stage.OK {
				concluded[e.Stage.Name] = true
			}
		}
	}
	for _, n := range []string{"differential", "peer_diff", "dep_localization"} {
		if !concluded[n] {
			t.Errorf("stage %s concluded nowhere: %+v", n, concluded)
		}
	}
	replayClean(t, c, dir, 3)

	// a behaviour change: peer diff off
	off, err := loadYAML(t, strings.Replace(body, "peer_diff: {enabled: true}", "peer_diff: {enabled: false}", 1))
	if err != nil {
		t.Fatal(err)
	}
	rs, err := Replay(context.Background(), off, attempts)
	if err != nil {
		t.Fatal(err)
	}
	if ReplayClean(rs) {
		t.Fatal("turning peer diff off replayed without a difference")
	}
}

// The serve wiring (Build) with trace on: AI path (scripted model, no live model in the replay), the accuracy gate
// over the ledger (its answers replayed), report-only mode. The Prometheus server is gone before the replay. A changed
// prompt (another max_turns) is a difference.
func TestTraceReplayBuildAI(t *testing.T) {
	start := time.Date(2026, 11, 27, 19, 31, 27, 0, time.UTC)
	fake := &fakePromHTTP{t: t, start: start}
	srv := httptest.NewServer(fake)
	dir := t.TempDir()
	yaml := strings.Replace(escalateBase, "%URL%", srv.URL, 1) + "trace: {enabled: true}\n"
	c, err := loadCfg(t, dir, yaml)
	if err != nil {
		t.Fatal(err)
	}
	store, ledger := newStore(), &fakeLedger{}
	b, err := Build(c, Wiring{
		Store:  func(*Config) (port.Store, error) { return store, nil },
		Ledger: func(*Config) (port.Ledger, error) { return ledger, nil },
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if b.Server.d.Trace == nil {
		t.Fatal("trace on, no tracer")
	}
	fb := b.Server.d.Reporter.(*MarkdownReporter).Runs.(*AIFallback) // the engine is wrapped; the fallback pointer is shared
	fb.D.Model = b.Server.d.Trace.Model(&scriptedModel{id: "primary-model", replies: []string{concludeJobError}})
	r, err := b.Server.Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Errors) > 0 || len(r.Reports) != 1 {
		t.Fatalf("report %+v", r)
	}
	srv.Close()
	tdir := filepath.Join(dir, "state", "traces")
	attempts, err := trace.Load(tdir)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("%d attempts, %v", len(attempts), err)
	}
	a := attempts[0]
	if len(a.Of(trace.KindModel)) == 0 || len(a.Of(trace.KindGate)) == 0 || len(a.Of(trace.KindQuery)) == 0 {
		t.Fatalf("model %d gate %d query %d", len(a.Of(trace.KindModel)), len(a.Of(trace.KindGate)), len(a.Of(trace.KindQuery)))
	}
	if d := a.Decision(); d == nil || d.State != StateReportOnly || d.Verdict == nil || d.Verdict.By != "ai" || d.Verdict.Conclusion == nil {
		t.Fatalf("decision %+v", d)
	}
	replayClean(t, c, tdir, 1)

	c2, err := loadCfg(t, t.TempDir(), strings.Replace(yaml, "max_turns: 4", "max_turns: 6", 1))
	if err != nil {
		t.Fatal(err)
	}
	rs, err := Replay(context.Background(), c2, attempts)
	if err != nil {
		t.Fatal(err)
	}
	if ReplayClean(rs) || !strings.Contains(rs[0].Diffs[len(rs[0].Diffs)-1].String(), "prompt changed") {
		t.Fatalf("a changed prompt replayed without a difference: %v", rs[0].Diffs)
	}
}

// Off (no trace section): nothing is wrapped — the engine is the diagnoser, the providers are the configured ones.
func TestTraceOffWrapsNothing(t *testing.T) {
	srv := httptest.NewServer(&fakePromHTTP{t: t})
	defer srv.Close()
	c, err := loadCfg(t, t.TempDir(), strings.Replace(escalateBase, "%URL%", srv.URL, 1))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Build(c, Wiring{Store: func(*Config) (port.Store, error) { return newStore(), nil }}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if b.Server.d.Trace != nil {
		t.Fatal("tracer without trace")
	}
	if _, ok := b.Server.d.Diagnoser.(*diagnose.Engine); !ok {
		t.Fatalf("diagnoser wrapped: %T", b.Server.d.Diagnoser)
	}
	for _, p := range b.Server.d.Context {
		if strings.Contains(trace.ProviderName(p), "trace.") {
			t.Fatalf("provider wrapped: %T", p)
		}
	}
}
