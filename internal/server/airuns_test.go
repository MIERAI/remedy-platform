package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/context/activity"
	"github.com/MIERAI/remedy-platform/internal/context/alertrule"
	"github.com/MIERAI/remedy-platform/internal/context/dbstate"
	"github.com/MIERAI/remedy-platform/internal/context/kubestate"
	"github.com/MIERAI/remedy-platform/internal/context/siblings"
	"github.com/MIERAI/remedy-platform/internal/context/signals"
	"github.com/MIERAI/remedy-platform/internal/context/workloadspec"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/kubelogs"
	"github.com/MIERAI/remedy-platform/internal/source/traces"
	"gopkg.in/yaml.v3"
)

// ai.runs_dir: every run is kept as JSON with its transcript; without it nothing is written.
func TestKeepAIRuns(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runs")
	f := &AIFallback{RunsDir: dir}
	run := &ai.Run{Transcript: []ai.Turn{{}}, Queries: 3}
	f.keep(contract.Symptom{ID: "a/b c"}, run, time.Date(2026, 12, 5, 4, 0, 0, 0, time.UTC))
	fs, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(fs) != 1 || filepath.Base(fs[0]) != "a_b_c-20261205T040000.000.json" {
		t.Fatalf("%v", fs)
	}
	b, _ := os.ReadFile(fs[0])
	var back ai.Run
	if json.Unmarshal(b, &back) != nil || back.Queries != 3 || len(back.Transcript) != 1 {
		t.Fatalf("%s", b)
	}
	(&AIFallback{}).keep(contract.Symptom{ID: "x"}, run, time.Now()) // off: no panic, nothing written
}

// Every document AlertDocs can give the model is known to the evidence trace (ai.DocMarkers), so a mention of it can be
// recognised; the run record (ai.runs_dir) carries context_docs / cited_docs and no document text.
func TestEvidenceTraceCoversAlertDocs(t *testing.T) {
	ann := map[string]string{}
	for _, k := range []string{alertrule.Annotation, contract.AnnotationRecentChange, workloadspec.AnnotationSpec, signals.AnnotationLoad,
		signals.AnnotationProbes, kubelogs.Annotation, siblings.Annotation, kubestate.AnnotationState, activity.Annotation,
		dbstate.AnnotationState, traces.Annotation} {
		ann[k] = "text of " + k
	}
	docs := AlertDocs(contract.Symptom{ID: "x", Annotations: ann})
	if len(docs) != len(ann)+1 {
		t.Fatalf("AlertDocs gave %d documents for %d annotations: a new document? %v", len(docs), len(ann), docs)
	}
	for name := range docs {
		if _, ok := ai.DocMarkers[name]; !ok {
			t.Errorf("document %q is not in ai.DocMarkers", name)
		}
	}
}

func TestKeepAIRunsHasEvidenceTrace(t *testing.T) {
	dir := t.TempDir()
	f := &AIFallback{RunsDir: dir}
	run := &ai.Run{ContextDocs: []ai.ContextDoc{{Name: "k8s_state", Chars: 120, Truncated: true}}, PromptLabels: 4, CitedDocs: []string{"k8s_state"}}
	f.keep(contract.Symptom{ID: "a"}, run, time.Date(2026, 12, 5, 4, 0, 0, 0, time.UTC))
	fs, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	b, _ := os.ReadFile(fs[0])
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m["prompt_labels"] != float64(4) || len(m["context_docs"].([]any)) != 1 || m["cited_docs"].([]any)[0] != "k8s_state" {
		t.Fatalf("%s", b)
	}
}

// ai.evidence_trace: on unless set to false; the escalation model follows the primary's setting.
func TestEvidenceTraceConfigSwitch(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		off  bool
	}{{"model: m\ncommand: [\"true\"]\n", false}, {"model: m\ncommand: [\"true\"]\nevidence_trace: true\n", false},
		{"model: m\ncommand: [\"true\"]\nevidence_trace: false\nescalate: {model: e, command: [\"true\"]}\n", true}} {
		var a AIConfig
		if err := yaml.Unmarshal([]byte(tc.yaml), &a); err != nil {
			t.Fatal(err)
		}
		fb, closeFn, err := (&Config{AI: &a}).BuildAI()
		if err != nil {
			t.Fatal(err)
		}
		if fb.D.NoEvidenceTrace != tc.off || (fb.Escalate != nil && fb.Escalate.NoEvidenceTrace != tc.off) {
			t.Errorf("%q: off=%v", tc.yaml, fb.D.NoEvidenceTrace)
		}
		_ = closeFn()
	}
}
