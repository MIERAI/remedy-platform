package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/context/peerdiff"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/deploc"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/diffdx"
	"github.com/MIERAI/remedy-platform/internal/pipeline"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/supervise"
	"github.com/MIERAI/remedy-platform/internal/trace"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

type panicProvider struct{}

func (panicProvider) Enrich(context.Context, *contract.Symptom) error { panic("provider bug") }

// hangProvider: never returns until release is closed, whatever ctx says (a plugin that ignores cancellation).
type hangProvider struct{ release chan struct{} }

func (h hangProvider) Enrich(_ context.Context, s *contract.Symptom) error {
	<-h.release
	s.Annotations = map[string]string{"late": "write"} // its own copy only
	return nil
}

type hangModel struct{ release chan struct{} }

func (hangModel) ID() string { return "hang-model" }
func (h hangModel) Complete(context.Context, string) (string, error) {
	<-h.release
	return "", nil
}

// supervisedServer: the three model-free stages' incidents (dx, peer, dep) of TestTraceReplayModelFreeStages, traced,
// with extra providers and stages in front.
func supervisedServer(t *testing.T, extra []port.ContextProvider, stage func(contract.Symptom) (contract.Diagnosis, bool),
	fallback port.Diagnoser, opts Options, ids ...string) (Report, []trace.Attempt, *memStore) {
	t.Helper()
	rules, _ := filepath.Abs("../../rules")
	c, err := loadYAML(t, "sources: {prometheus: {type: prometheus, url: 'http://x'}}\nrules: ["+rules+"]\n"+
		"kube_state: {kubeconfig: /k}\nworkload_spec: true\nvocab: v0.2\npeer_diff: {enabled: true}\ndifferential: {enabled: true}\ndep_localization: {}\n")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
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
	if stage != nil {
		eng.Stages = append([]pipeline.Stage{diagnose.FuncStage{N: "boom", F: stage}}, eng.Stages...)
	}
	eng.Fallback, eng.Timeouts = fallback, opts.Timeouts
	store := newStore()
	forge := &fakeForge{prs: map[string]port.PR{}}
	srv, err := New(Deps{Context: append([]port.ContextProvider{ctxs}, extra...), Diagnoser: tr.Diagnoser("engine", eng), Store: store, Trace: tr,
		Proposer: &fakeProposer{forge: forge}, Forge: forge, Verifier: &verify.Verifier{Sources: srcs, Hold: verify.NewMemHold()},
		Now: func() time.Time { return at.Add(2 * time.Minute) }}, opts)
	if err != nil {
		t.Fatal(err)
	}
	var syms []contract.Symptom
	for _, id := range ids {
		syms = append(syms, contract.Symptom{Schema: contract.SchemaSymptom, ID: id, Fingerprint: "fp-" + id, Kind: "custom", Source: "manual",
			StartsAt: at, Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "api"}})
	}
	if err := srv.Accept(context.Background(), syms); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var r Report
	go func() {
		defer close(done)
		if r, err = srv.Once(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the pass did not complete")
	}
	attempts, err := trace.Load(dir)
	if err != nil || len(attempts) != len(ids) {
		t.Fatalf("%d attempts, %v", len(attempts), err)
	}
	return r, attempts, store
}

func faults(as []trace.Attempt) map[string]int {
	out := map[string]int{}
	for _, a := range as {
		for _, e := range a.Of(trace.KindFault) {
			out[e.Fault.Kind+"/"+e.Fault.Name+"/"+e.Fault.Cause]++
		}
	}
	return out
}

// every incident concluded by its model-free stage
func concludedAll(t *testing.T, store *memStore, ids ...string) {
	t.Helper()
	for _, inc := range store.inc {
		if inc.Diagnosis == nil || inc.Diagnosis.Conclusion == nil {
			t.Errorf("%s: no conclusion: %+v", inc.Symptom.ID, inc.Diagnosis)
		}
	}
	if len(store.inc) != len(ids) {
		t.Errorf("%d incidents, want %d", len(store.inc), len(ids))
	}
}

// A panicking and a hanging context provider, a panicking model-free stage: the pass completes, every stage behind
// them still concludes, and the trace and the counters record each fault.
func TestSupervisePanickingProviderHangingProviderPanickingStage(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	before := supervise.Count(supervise.Context, supervise.Timeout)
	boom := func(contract.Symptom) (contract.Diagnosis, bool) { panic("stage bug") }
	ids := []string{"dx", "peer", "dep"}
	r, attempts, store := supervisedServer(t, []port.ContextProvider{panicProvider{}, hangProvider{release}}, boom, nil,
		Options{Timeouts: supervise.Timeouts{supervise.Context: 50 * time.Millisecond}}, ids...)
	concludedAll(t, store, ids...)
	f := faults(attempts)
	for _, k := range []string{"context/server.panicProvider/panic", "context/server.hangProvider/timeout", "stage/boom/panic"} {
		if f[k] != 3 {
			t.Errorf("fault %s recorded %d times, want 3: %v", k, f[k], f)
		}
	}
	if n := len(r.Errors); n != 6 { // per incident: the two providers
		t.Errorf("%d errors: %v", n, r.Errors)
	}
	if got := supervise.Count(supervise.Context, supervise.Timeout) - before; got != 3 {
		t.Errorf("context timeouts counted %d", got)
	}
	for _, inc := range store.inc {
		if inc.Symptom.Annotations["late"] != "" {
			t.Errorf("%s: an abandoned provider's write reached the symptom", inc.ID)
		}
	}
}

// A hanging model: the AI fallback abstains at its bound, the model-free stages conclude instead (the fixed flow), the
// trace records the fault.
func TestSuperviseHangingModel(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	fb := &ai.Diagnoser{Model: hangModel{release}}
	ids := []string{"dx", "dep"}
	_, attempts, store := supervisedServer(t, nil, nil, fb, Options{Timeouts: supervise.Timeouts{supervise.AI: 100 * time.Millisecond}}, ids...)
	concludedAll(t, store, ids...)
	if f := faults(attempts); f["ai/fallback/timeout"] != 2 {
		t.Errorf("faults %v", f)
	}
}

type panicProposer struct{}

func (panicProposer) Propose(context.Context, port.Incident) (ProposeResult, error) {
	panic("fixer bug")
}

// The safety net around an incident's step: a proposer (fixer plugin, forge) that panics costs that step — an error of
// the pass, the incident stays diagnosed and is proposed again next pass — never the pass or the process.
func TestSupervisePanickingProposer(t *testing.T) {
	h := newHarness(t, Options{})
	h.s.d.Proposer = panicProposer{}
	h.fire("FactoryHotKeySkew")
	r := h.once(t)
	if inc := h.only(t); inc.State != StateDiagnosed || len(r.Errors) != 1 || !strings.Contains(r.Errors[0], "fixer bug") {
		t.Fatalf("%s %v", inc.State, r.Errors)
	}
}
