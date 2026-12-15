package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/learn"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

const screenCandidate = `# learned candidate
knowledge:
  schema: knowledge/v1
  id: heap-leak
  kind: rule
  version: 1
  status: shadow
  provenance: {by: model, ref: m, incidents: [INC-1, INC-2]}
schema: rule/v1
id: heap-leak
category: memory_leak
when: {target_kind: [k8s-workload]}
evidence:
  - {name: heap, source: bundle, query: "metric:heap"}
match: heap > 100
cause: 堆内存泄漏
layer: L3
fix: {plugin: issue, op: open-issue, fields: {title: x}}
priority: 10
`

func screenLedgerDir(t *testing.T) string {
	dir := t.TempDir()
	l := learn.DirLedger{Dir: dir}
	at := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	add := func(id, cat, name string, heap float64) {
		v := heap
		o := contract.Outcome{Schema: contract.SchemaOutcome, Incident: id, Category: cat, By: "ai", State: contract.OutcomeResolved,
			Verified: []string{contract.VerifiedSymptom, contract.VerifiedCause}, At: at}
		c := &contract.Case{Schema: contract.SchemaCase, ID: id, Expect: contract.CaseExpect{NoMatch: true},
			Symptom:  contract.Symptom{ID: id, Kind: "custom", Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: name}},
			Recorded: map[string]contract.Recorded{"heap": {Source: "bundle", Query: "metric:heap", Value: &v}}}
		if _, err := l.RecordOutcome(context.Background(), o, c); err != nil {
			t.Fatal(err)
		}
	}
	add("INC-1", "memory_leak", "api", 500)
	add("INC-2", "memory_leak", "web", 700)
	add("INC-3", "cpu_saturation", "api", 10)
	return dir
}

func writeCorpusCase(t *testing.T, dir, id string, heap float64) {
	c := contract.Case{Schema: contract.SchemaCase, ID: id, Expect: contract.CaseExpect{NoMatch: true},
		Symptom:  contract.Symptom{Kind: "custom", Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "api"}},
		Recorded: map[string]contract.Recorded{"heap": {Source: "bundle", Query: "metric:heap", Value: &heap}}}
	b, _ := json.Marshal(c)
	os.WriteFile(filepath.Join(dir, id+".json"), b, 0o644)
}

func TestKnowledgeScreenWritesEnvelope(t *testing.T) {
	ledger, rules, corpus := screenLedgerDir(t), t.TempDir(), t.TempDir()
	writeCorpusCase(t, corpus, "normal-1", 20)
	cand := filepath.Join(t.TempDir(), "heap-leak.yaml")
	os.WriteFile(cand, []byte(screenCandidate), 0o644)
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	if err := runKnowledge(&out, []string{"screen", "--dir", ledger, "--rules", rules, "--corpus", corpus, cand}); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "heap-leak@1  PASS → shadow") || !strings.Contains(out.String(), "screened 2 cases") {
		t.Fatalf("%s", out.String())
	}
	b, _ := os.ReadFile(cand)
	rs, err := rule.Parse(b, cand)
	if err != nil {
		t.Fatal(err)
	}
	env := rs[0].Knowledge
	if env.Status != "shadow" || env.Screening == nil || env.Screening.Result != contract.ScreenPass || env.Screening.Signatures != 2 ||
		len(env.History) != 1 || !strings.HasPrefix(string(b), "# learned candidate\nknowledge:\n") {
		t.Fatalf("%s", b)
	}
	// a control case it fires on: rejected, written back as demoted with the reason, and an error
	writeCorpusCase(t, corpus, "control-1", 900)
	out.Reset()
	err = runKnowledgeScreen(&out, []string{"--dir", ledger, "--rules", rules, "--corpus", corpus, cand}, now)
	if err == nil || !strings.Contains(err.Error(), "1 of 1 candidates rejected") || !strings.Contains(out.String(), "control-1 (corpus, is no fault)") {
		t.Fatalf("%v\n%s", err, out.String())
	}
	b, _ = os.ReadFile(cand)
	rs, _ = rule.Parse(b, cand)
	if env := rs[0].Knowledge; env.Status != "demoted" || env.Screening.Result != contract.ScreenFail || env.Screening.WrongFires != 1 ||
		len(env.History) != 2 || strings.Count(string(b), "knowledge:") != 1 {
		t.Fatalf("%s", b)
	}
	// --dry-run writes nothing; an active candidate is refused
	before, _ := os.ReadFile(cand)
	runKnowledgeScreen(&out, []string{"--dir", ledger, "--rules", rules, "--corpus", corpus, "--dry-run", cand}, now)
	if after, _ := os.ReadFile(cand); !bytes.Equal(before, after) {
		t.Error("dry run wrote")
	}
	os.WriteFile(cand, []byte(strings.Replace(screenCandidate, "status: shadow", "status: active", 1)), 0o644)
	if err := runKnowledgeScreen(&out, []string{"--dir", ledger, "--rules", rules, "--corpus", corpus, cand}, now); err == nil ||
		!strings.Contains(err.Error(), "status active") {
		t.Fatalf("active: %v", err)
	}
}
