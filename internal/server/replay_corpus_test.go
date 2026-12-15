package server

// The replay corpus of the refactoring gate (architecture v2, design §6.27): the recorded cases (testdata/cases) and a
// few synthetic incidents through the loop with trace on, under several configurations — rules in PR mode and in
// report-only mode, the switches (vocabulary v0.3, fixes_2026_12_14, lab tier, an allow-list), the model-free stages,
// and the AI path with a scripted model. Each variant is a directory with its remedy.yaml, a copy of the rules and the
// traces, so `remedy replay --trace <v>/traces --config <v>/remedy.yaml` replays it with no cluster, no Prometheus and
// no model.
//
//	REMEDY_REPLAY_CORPUS=<dir> go test ./internal/server -run TestReplayCorpus
//	    writes the corpus to <dir> (once, before a refactoring); scripts/replay-gate.sh <dir> then replays it with the
//	    remedy binary of every step: any difference is a behaviour change.
//
// Without the variable the corpus goes to a temporary directory and is replayed at once (the round trip under the same
// code). Nothing environment-specific is written: the cases are the repository's own.

import (
	"context"
	"io/fs"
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
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
	"github.com/MIERAI/remedy-platform/internal/trace"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

// corpusVariant: one configuration the cases are run under.
type corpusVariant struct {
	name       string
	yaml       string // remedy.yaml (rules: [rules] is the copy next to it)
	reportOnly bool
	cases      bool // every recorded case
	stages     bool // the synthetic stage incidents (differential, peer diff, dependency localization)
	conflict   bool // and the one two stages conclude differently on (the conservative arbitration's conflict)
}

var corpusVariants = []corpusVariant{
	{name: "rules-pr", yaml: "mode: pr\nrules: [rules]\n", cases: true},
	{name: "rules-report-only", yaml: "mode: report-only\nreports: reports\nrules: [rules]\n", reportOnly: true, cases: true},
	{name: "switches", cases: true, yaml: "mode: pr\nlab: true\ndata_class: synthetic\nrules: [rules]\n" +
		"kube_state: {kubeconfig: /k}\nworkload_spec: true\nvocab: v0.3\n" +
		"fixes_2026_12_14: {origin: true, stray_over_drift: true, drift_memory: true}\n" +
		"action_policy:\n  tier: lab\n  allow:\n    min_confidence: 0.8\n    needs_human: true\n" +
		"    rules:\n      - {where: runtime_config, actions: []}\n      - {where: capacity, actions: [gitops/set-replicas]}\n" +
		"    default: [revert, fix, gitops/resync]\n    mitigations: [gitops/rollback]\n"},
	{name: "stages", cases: true, stages: true, yaml: corpusStagesYAML},
	{name: "stages-conservative", cases: true, stages: true, conflict: true, yaml: corpusStagesYAML + "pipeline: {arbitration: conservative}\n"},
}

const corpusStagesYAML = "mode: pr\nsources: {prometheus: {type: prometheus, url: 'http://x'}}\nrules: [rules]\n" +
	"kube_state: {kubeconfig: /k}\nworkload_spec: true\nvocab: v0.2\npeer_diff: {enabled: true}\ndifferential: {enabled: true}\ndep_localization: {}\n"

// corpusAIReplies: the AI variants (report-only mode, the alert of fakePromHTTP): what the scripted model answers.
var corpusAIReplies = map[string][]string{
	"ai-conclude": {concludeJobError},
	"ai-give-up":  {`{"action":"give_up","reason":"no category fits the evidence"}`},
}

func TestReplayCorpus(t *testing.T) {
	root := os.Getenv("REMEDY_REPLAY_CORPUS")
	write := root != ""
	if !write {
		root = t.TempDir()
	} else if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	cases, err := diagnose.LoadCases("../../testdata/cases")
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, v := range corpusVariants {
		dir := filepath.Join(root, v.name)
		c := corpusConfig(t, dir, v.yaml)
		tr := &trace.Tracer{Dir: filepath.Join(dir, "traces")}
		n := 0
		if v.cases {
			for _, cs := range cases {
				at := cs.Symptom.StartsAt
				if at.IsZero() {
					at = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
				}
				corpusRun(t, c, tr, v.reportOnly, casesrc.NewSources(cs), nil, at, cs.Symptom)
				n++
			}
		}
		if v.stages {
			at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
			srcs := Sources{"prometheus": &promFake{values: map[string]*float64{}}}
			ss := corpusStageSymptoms(at, v.conflict)
			corpusRun(t, c, tr, v.reportOnly, srcs, []port.ContextProvider{corpusStageContexts}, at, ss...)
			n += len(ss)
		}
		total += corpusReplay(t, c, filepath.Join(dir, "traces"), n)
	}
	names := []string{"ai-conclude", "ai-give-up"}
	for _, name := range names {
		total += corpusAI(t, filepath.Join(root, name), corpusAIReplies[name])
	}
	t.Logf("replay corpus: %d attempts in %s", total, root)
}

// corpusConfig writes dir/remedy.yaml and a copy of the rules next to it, and loads it.
func corpusConfig(t *testing.T, dir, yaml string) *Config {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	copyDir(t, "../../rules", filepath.Join(dir, "rules"))
	c, err := loadCfg(t, dir, yaml)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func copyDir(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(to, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(to, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// corpusRun: one pass of a fresh server over ss (rules engine of c over srcs, traced like Build does).
func corpusRun(t *testing.T, c *Config, tr *trace.Tracer, reportOnly bool, srcs port.Sources, ctxs []port.ContextProvider, at time.Time, ss ...contract.Symptom) {
	t.Helper()
	eng, err := ruleEngine(c, srcs)
	if err != nil {
		t.Fatal(err)
	}
	forge := &fakeForge{prs: map[string]port.PR{}}
	d := Deps{Context: tr.Contexts(ctxs), Diagnoser: c.traceDiagnoser(tr, eng, nil), Store: newStore(), Trace: tr,
		Proposer: traceProposer(tr, &fakeProposer{forge: forge}), Forge: forge, Verifier: &verify.Verifier{Sources: srcs, Hold: verify.NewMemHold()},
		Reporter: &nopReporter{}, Now: func() time.Time { return at.Add(2 * time.Minute) }}
	srv, err := New(d, Options{ReportOnly: reportOnly, PolicyTier: c.PolicyTier(), Allow: c.AllowPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Accept(context.Background(), ss); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// corpusReplay: the traces in dir replay under c without a difference; the number of attempts.
func corpusReplay(t *testing.T, c *Config, dir string, min int) int {
	t.Helper()
	attempts, err := trace.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) < min {
		t.Fatalf("%s: %d attempts, want at least %d", dir, len(attempts), min)
	}
	rs, err := Replay(context.Background(), c, attempts)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rs {
		if r.Skipped != "" {
			t.Errorf("%s #%d skipped: %s", r.Incident, r.Attempt, r.Skipped)
		}
		for _, d := range r.Diffs {
			t.Errorf("%s %s #%d: %s", filepath.Base(filepath.Dir(dir)), r.Incident, r.Attempt, d)
		}
	}
	return len(rs)
}

// corpusAI: the serve wiring with the AI against a fake Prometheus (gone before the replay) and a scripted model.
func corpusAI(t *testing.T, dir string, replies []string) int {
	t.Helper()
	start := time.Date(2026, 11, 27, 19, 31, 27, 0, time.UTC)
	srv := httptest.NewServer(&fakePromHTTP{t: t, start: start})
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	yaml := strings.Replace(escalateBase, "%URL%", srv.URL, 1) + "trace: {enabled: true}\n"
	c, err := loadCfg(t, dir, yaml)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Build(c, Wiring{
		Store:  func(*Config) (port.Store, error) { return newStore(), nil },
		Ledger: func(*Config) (port.Ledger, error) { return &fakeLedger{}, nil },
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	fb := b.Server.d.Reporter.(*MarkdownReporter).Runs.(*AIFallback)
	fb.D.Model = b.Server.d.Trace.Model(&scriptedModel{id: "primary-model", replies: replies})
	if _, err := b.Server.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv.Close()
	// the replay reads the configuration as the CLI does; the Prometheus URL is never queried
	return corpusReplay(t, c, filepath.Join(dir, "state", "traces"), 1)
}

// corpusStageSymptoms: one incident per model-free stage (and one none of them concludes on).
func corpusStageSymptoms(at time.Time, conflict bool) []contract.Symptom {
	var out []contract.Symptom
	ids := []string{"stage-dx", "stage-peer", "stage-dep", "stage-none"}
	if conflict {
		ids = append(ids, "stage-conflict")
	}
	for _, id := range ids {
		out = append(out, contract.Symptom{Schema: contract.SchemaSymptom, ID: id, Fingerprint: "fp-" + id, Kind: "custom", Source: "manual", StartsAt: at,
			Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "api"}})
	}
	return out
}

var corpusStageContexts = labelsBy{
	"stage-dx": {Target: contract.Target{Kind: "Node", Labels: map[string]string{}}, Annotations: map[string]string{
		diffdx.NodeComponentsAnnotation: "NOT RUNNING: kubelet on node w2 — Active: inactive (dead)"}},
	"stage-peer": {Target: contract.Target{Labels: map[string]string{peerdiff.LabelResult: "decisive", peerdiff.LabelKind: "env",
		peerdiff.LabelObject: "Deployment/api", peerdiff.LabelDeclared: "good", peerdiff.LabelAction: "resync",
		peerdiff.LabelWhere: "startup_config", peerdiff.LabelBad: "1", peerdiff.LabelGood: "1"}}},
	"stage-dep": {Target: contract.Target{Labels: map[string]string{deploc.LabelVerdict: deploc.VerdictSuspect, deploc.LabelSuspect: "StatefulSet/postgres",
		deploc.LabelSignals: "image_pull", deploc.LabelPath: "api>postgres"}}},
	// peer diff blames the workload's own startup config, dependency localization its upstream: a conflict
	"stage-conflict": {Target: contract.Target{Labels: map[string]string{peerdiff.LabelResult: "decisive", peerdiff.LabelKind: "env",
		peerdiff.LabelObject: "Deployment/api", peerdiff.LabelDeclared: "good", peerdiff.LabelAction: "resync",
		peerdiff.LabelWhere: "startup_config", peerdiff.LabelBad: "1", peerdiff.LabelGood: "1",
		deploc.LabelVerdict: deploc.VerdictSuspect, deploc.LabelSuspect: "StatefulSet/postgres",
		deploc.LabelSignals: "image_pull", deploc.LabelPath: "api>postgres"}}},
}
