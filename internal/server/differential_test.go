package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diffdx"
)

// differential: off unless enabled (no stage); on = the shipped trees, or a directory's; a broken tree directory is a
// configuration error; the stage runs first of the model-free stages.
func TestDifferentialConfig(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad")
	if err := os.MkdirAll(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "x.yaml"), []byte("version: 1\ntree: x\ncandidates: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body, err string
		on              bool
	}{
		{"absent", "", "", false},
		{"disabled", "differential: {enabled: false}\n", "", false},
		{"builtin", "differential: {enabled: true}\n", "", true},
		{"broken dir", "differential: {enabled: true, trees: " + bad + "}\n", "candidates", false},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
			continue
		}
		if err != nil {
			continue
		}
		if (len(c.modelFreeStages()) == 1) != tc.on {
			t.Errorf("%s: %d stages", tc.name, len(c.modelFreeStages()))
		}
	}
}

func TestDifferentialFirst(t *testing.T) {
	c, err := loadYAML(t, labBase+"kube_state: {kubeconfig: /k}\nworkload_spec: true\ndifferential: {enabled: true}\ndep_localization: {}\n")
	if err != nil {
		t.Fatal(err)
	}
	st := c.modelFreeStages()
	if len(st) != 2 {
		t.Fatalf("%d stages", len(st))
	}
	s := contract.Symptom{ID: "s1", Target: contract.Target{Kind: "Node", Name: "w2"},
		Annotations: map[string]string{diffdx.NodeComponentsAnnotation: "NOT RUNNING: kubelet on node w2 — Active: inactive (dead)"}}
	d, ok := st[0](s)
	if !ok || !strings.HasPrefix(d.Rule, diffdx.RulePrefix) || !d.ReportOnly {
		t.Fatalf("first stage: ok=%v rule=%q report_only=%v", ok, d.Rule, d.ReportOnly)
	}
}
