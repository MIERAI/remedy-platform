package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckEvidence(t *testing.T) {
	out := t.TempDir()
	d := filepath.Join(out, "inputs", "fx", "inc-1")
	_ = os.MkdirAll(d, 0o755)
	txt := "=== system ===\nSYS\n=== prompt ===\n## Incident\n<<<DATA NONCE symptom>>>\nkind: x\n<<<END DATA NONCE symptom>>>\n" +
		"<<<DATA NONCE doc:k8s_state>>>\nDependency: web names Service users (env USERS_URL), which does not exist\n<<<END DATA NONCE doc:k8s_state>>>\n"
	_ = os.WriteFile(filepath.Join(d, "r1-call-001.txt"), []byte(txt), 0o644)
	rep := &ReplayReport{Results: []ReplayScenario{
		{ID: "fx", Runs: []ReplayRun{{Final: "report-only"}}},
		{ID: "rules", Runs: []ReplayRun{{Final: "pr", Primary: IncidentResult{By: "rule", Category: "job_failure"}}}},
	}}
	es := []EvidenceExpect{
		{Fixture: "fx", Block: "doc:k8s_state", Contains: []string{"Service users"}, Matches: []string{`which does not exist`}, Absent: []string{"Ready endpoint"}},
		{Fixture: "fx", Block: "doc:k8s_state", Contains: []string{"Service orders"}},
		{Fixture: "fx", Block: "doc:logs", Contains: []string{"x"}},
		{Fixture: "rules", Block: "doc:k8s_state", Contains: []string{"x"}},
		{Fixture: "missing", Block: "system"},
		{Fixture: "fx", Block: "system", Contains: []string{"SYS"}, Incident: "inc-1"},
	}
	es = append(es, EvidenceExpect{Fixture: "rules"})
	es[len(es)-1].Outcome = &struct {
		By       string `yaml:"by,omitempty" json:"by,omitempty"`
		Category string `yaml:"category,omitempty" json:"category,omitempty"`
		Final    string `yaml:"final,omitempty" json:"final,omitempty"`
	}{By: "rule", Category: "job_failure", Final: "pr"}
	res := checkEvidence(out, rep, es)
	want := []bool{true, false, false, false, false, true, true}
	for i, r := range res {
		if r.OK != want[i] {
			t.Errorf("expectation %d: ok=%v failures=%v", i+1, r.OK, r.Failures)
		}
	}
	if !strings.Contains(strings.Join(res[2].Failures, ""), "no block doc:logs") {
		t.Errorf("missing block not named: %v", res[2].Failures)
	}
	if !strings.Contains(strings.Join(res[3].Failures, ""), "rules decided") {
		t.Errorf("rules-only fixture: %v", res[3].Failures)
	}
}
