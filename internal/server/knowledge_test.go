package server

import (
	"bytes"
	"os"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/knowledge"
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
