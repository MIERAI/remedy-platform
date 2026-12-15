package server

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/knowledge"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// The built-in checklist entries are the copy the domain experts use, and the eval copy gives the same entries.
func TestLoadKnowledgeBuiltins(t *testing.T) {
	builtin, err := LoadKnowledge(nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	c := builtin.Counts()
	if c[knowledge.KindRule][knowledge.StatusActive] != 0 || c[knowledge.KindTree][knowledge.StatusActive] == 0 ||
		c[knowledge.KindChecklist][knowledge.StatusActive] != len(checklistDomains) {
		t.Fatalf("counts %v", c)
	}
	for name := range checklistDomains {
		if _, ok := builtin.Get(knowledge.PrefixChecklist + name); !ok {
			t.Errorf("no checklist entry for %s", name)
		}
	}
	eval, err := LoadKnowledge(nil, "", "../../eval/discriminate/k8s-lookalike.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(eval.Entries) != len(builtin.Entries) {
		t.Fatalf("eval copy: %d entries, built-in %d", len(eval.Entries), len(builtin.Entries))
	}
}

// Loading the knowledge view writes nothing: the rule files are byte-identical afterwards.
func TestLoadKnowledgeReadOnly(t *testing.T) {
	before, err := os.ReadFile("../../rules/drift-resync.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKnowledge([]string{"../../rules"}, "", ""); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile("../../rules/drift-resync.yaml")
	if !bytes.Equal(before, after) {
		t.Fatal("rule file changed")
	}
	if _, err := LoadKnowledge([]string{"../../rules", "../../rules"}, "", ""); err == nil {
		t.Fatal("the same rules twice accepted")
	}
}

// The engine fills entry and changes nothing else; outcomes copy it from the diagnosis or the proposal.
func TestEntryOnDiagnosisAndOutcome(t *testing.T) {
	set, err := LoadKnowledge([]string{"../../rules"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	con := &contract.Conclusion{Category: "config_drift", Layer: "L1"}
	in := contract.Diagnosis{Schema: contract.SchemaDiagnosis, By: "rule", Rule: "drift-resync", Conclusion: con, Reason: "r"}
	if set.EntryOf(contract.Diagnosis{By: "ai", Model: "m", Conclusion: con}) != "" {
		t.Fatal("model diagnosis has an entry")
	}
	st := stageEntries(func(contract.Symptom) (contract.Diagnosis, bool) { return in, true }, set)
	if d, ok := st(contract.Symptom{}); !ok || d.Entry != "drift-resync@1" {
		t.Fatalf("stage entry %q", d.Entry)
	}

	d := in
	d.Entry = "drift-resync@1"
	now := time.Now().UTC()
	if o := outcome(port.Incident{ID: "i", Diagnosis: &d}, contract.OutcomeResolved, now, ""); o.Entry != "drift-resync@1" {
		t.Fatalf("outcome from diagnosis: %q", o.Entry)
	}
	p := &contract.Proposal{ID: "p", Diagnosis: contract.DiagnosisRef{By: "rule", Rule: "drift-resync", Entry: "drift-resync@1"}}
	if o := outcome(port.Incident{ID: "i", Proposal: p}, contract.OutcomeResolved, now, ""); o.Entry != "drift-resync@1" {
		t.Fatalf("outcome from proposal: %q", o.Entry)
	}
	if o := outcome(port.Incident{ID: "i"}, contract.OutcomeResolved, now, ""); o.Entry != "" {
		t.Fatalf("outcome without diagnosis: %q", o.Entry)
	}
	b, _ := json.Marshal(outcome(port.Incident{ID: "i", Diagnosis: &in}, contract.OutcomeResolved, now, ""))
	if bytes.Contains(b, []byte(`"entry"`)) {
		t.Fatalf("empty entry written: %s", b)
	}
}

// Build and replay wire the engine's entry resolver from its own rules (and trees when the differential is on).
func TestEngineEntryWired(t *testing.T) {
	dir := t.TempDir()
	rules, _ := filepath.Abs("../../rules")
	p := filepath.Join(dir, "remedy.yaml")
	body := "mode: pr\nsources: {prometheus: {type: prometheus, url: 'http://x'}}\nrules: [" + rules + "]\ndifferential: {enabled: true}\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := ruleEngine(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if eng.Entry != nil {
		t.Fatal("entry resolver before wiring")
	}
	c.traceDiagnoser(nil, eng, nil)
	con := &contract.Conclusion{Category: "x"}
	if eng.Entry == nil || eng.Entry(contract.Diagnosis{By: "rule", Rule: "drift-resync", Conclusion: con}) != "drift-resync@1" ||
		eng.Entry(contract.Diagnosis{By: "rule", Rule: "diffdx:image/wrong_reference", Conclusion: con}) != "diffdx:image@1" {
		t.Fatal("entry resolver not wired")
	}
}
