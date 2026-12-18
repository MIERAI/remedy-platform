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

const retestHeap = `knowledge:
  schema: knowledge/v1
  id: heap-leak
  kind: rule
  version: 1
  status: demoted
  provenance: {by: model}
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

const retestCPU = `{"schema":"rule/v1","id":"cpu-high","category":"cpu_saturation","when":{"target_kind":["k8s-workload"]},
 "evidence":[{"name":"cpu","source":"bundle","query":"metric:cpu"}],
 "match":"cpu > 0.9","cause":"CPU 打满","layer":"L1","fix":{"plugin":"issue","op":"open-issue","fields":{"title":"cpu"}},"priority":10}
`

// retestRepo: a data repository with a dormant leak rule, an active cpu rule and one leak the model fixed (the cpu rule
// missed it).
func retestRepo(t *testing.T) string {
	t.Helper()
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(dir, "data")
	if err := os.MkdirAll(filepath.Join(repo, "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	for n, s := range map[string]string{"heap-leak.yaml": retestHeap, "cpu-high.yaml": retestCPU} {
		if err := os.WriteFile(filepath.Join(repo, "rules", n), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	o := contract.Outcome{Schema: contract.SchemaOutcome, Incident: "inc-leak", By: "ai", Category: "memory_leak",
		State: contract.OutcomeResolved, Verified: []string{contract.VerifiedSymptom, contract.VerifiedCause},
		Cure: contract.CureCauseRemoved, At: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)}
	v, w := 900.0, 0.1
	c := &contract.Case{Schema: contract.SchemaCase, ID: "inc-leak",
		Recorded: map[string]contract.Recorded{"heap": {Value: &v}, "cpu": {Value: &w}},
		Symptom:  contract.Symptom{ID: "inc-leak", Kind: "custom", Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "api"}}}
	if _, err := (learn.DirLedger{Dir: repo}).RecordOutcome(context.Background(), o, c); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "init", "-q", "-b", "main")
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-qm", "init")
	return repo
}

func TestKnowledgeRetestWakes(t *testing.T) {
	repo := retestRepo(t)
	args := []string{"retest", "--ledger", repo, "--rules", filepath.Join(repo, "rules")}
	var b bytes.Buffer
	if err := runKnowledge(&b, args); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1 dormant rule entries, 1 recent cases with a verified answer (1 where the active path failed)",
		"heap-leak@1  WAKE → shadow", "right on 1 [inc-leak]", "branch knowledge-status/heap-leak-v1-shadow [planned]"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in\n%s", want, b.String())
		}
	}
	b.Reset()
	if err := runKnowledge(&b, append(args, "--pr", "--json")); err != nil {
		t.Fatal(err)
	}
	var rs []retestResult
	if err := json.Unmarshal(b.Bytes(), &rs); err != nil || len(rs) != 1 || rs[0].Apply == nil || rs[0].Apply.State != "opened" {
		t.Fatalf("%v %s", err, b.String())
	}
	got, err := rule.Parse([]byte(gitIn(t, repo, "show", "knowledge-status/heap-leak-v1-shadow:rules/heap-leak.yaml")), "x.yaml")
	if err != nil || got[0].Knowledge.Status != "shadow" || !strings.Contains(got[0].Knowledge.History[0].Why, "demoted → shadow: retest") {
		t.Fatalf("%v %+v", err, got[0].Knowledge)
	}
	if strings.Contains(gitIn(t, repo, "show", "main:rules/heap-leak.yaml"), "status: shadow") {
		t.Fatal("main changed")
	}
}

// With a config, the switch must be on.
func TestKnowledgeRetestNeedsSwitch(t *testing.T) {
	repo := retestRepo(t)
	cfg := filepath.Join(t.TempDir(), "remedy.yaml")
	body := "mode: report-only\nreports: r\nsources: {prometheus: {type: prometheus, url: 'http://x'}}\nrules: [" + filepath.Join(repo, "rules") + "]\n"
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := runKnowledge(&b, []string{"retest", "--dir", repo, "--config", cfg}); err == nil || !strings.Contains(err.Error(), "dormant is off") {
		t.Fatalf("%v", err)
	}
	body += "knowledge_policy: {version: remedy.knowledge-policy/v1, dormant: {recent: 50}}\n"
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	b.Reset()
	if err := runKnowledge(&b, []string{"retest", "--dir", repo, "--config", cfg}); err != nil || !strings.Contains(b.String(), "WAKE") {
		t.Fatalf("%v %s", err, b.String())
	}
}
