package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKnowledgeListRules(t *testing.T) {
	var out bytes.Buffer
	if err := runKnowledge(&out, []string{"list", "--rules", "../../rules"}); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for _, want := range []string{"rule       drift-resync", "tree       diffdx:admission", "checklist  lookalike:image-pull",
		"builtin:domain_lookalike.yaml", "kind  active  shadow  demoted  total"} {
		if !strings.Contains(s, want) {
			t.Errorf("no %q in\n%s", want, s)
		}
	}
	if !strings.Contains(s, "tree       9       0        0      9") || !strings.Contains(s, "checklist       3       0        0      3") {
		t.Errorf("counts:\n%s", s)
	}
}

// With a config: its rule directories, its tree directory and its checklist file.
func TestKnowledgeListConfig(t *testing.T) {
	dir := t.TempDir()
	trees := filepath.Join(dir, "trees")
	if err := os.MkdirAll(trees, 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../../internal/diffdx/trees/image.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(trees, "image.yaml"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	rules, _ := filepath.Abs("../../rules")
	chk, _ := filepath.Abs("../../eval/discriminate/k8s-lookalike.yaml")
	p := filepath.Join(dir, "remedy.yaml")
	body := "mode: pr\nsources: {prometheus: {type: prometheus, url: 'http://x'}}\nrules: [" + rules + "]\n" +
		"differential: {enabled: true, trees: trees}\nai: {model: m, sources: [prometheus]}\ndomain: {checklist: " + chk + "}\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runKnowledge(&out, []string{"list", "--config", p}); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.Contains(s, "tree       1       0        0      1") || !strings.Contains(s, filepath.Join(trees, "image.yaml")) ||
		!strings.Contains(s, chk) || !strings.Contains(s, "drift-resync") {
		t.Errorf("config listing:\n%s", s)
	}
}

func TestKnowledgeUsage(t *testing.T) {
	var out bytes.Buffer
	for _, args := range [][]string{nil, {"show"}, {"list", "extra"}} {
		if err := runKnowledge(&out, args); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}
