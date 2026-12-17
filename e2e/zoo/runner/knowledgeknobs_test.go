package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// learnedDir: a knowledge directory with one learned shadow rule (a copy of a product rule under another id).
func learnedDir(t *testing.T, overrides bool) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "k")
	if err := os.MkdirAll(filepath.Join(dir, "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../../rules/auth-failure-manual.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s := strings.ReplaceAll(string(raw), "auth-failure-manual", "learned-auth")
	s = strings.Replace(s, "status: active", "status: shadow", 1)
	if err := os.WriteFile(filepath.Join(dir, "rules", "learned-auth.yaml"), []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
	if overrides {
		ov := "schema: knowledge-overrides/v1\noverrides:\n  - {id: drift-resync, status: shadow, reason: lab, date: 2026-12-16}\n"
		if err := os.WriteFile(filepath.Join(dir, "overrides.yaml"), []byte(ov), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestKnowledgeKnobs(t *testing.T) {
	dir := t.TempDir()
	// the product rules the template names (@REPO@/rules)
	if err := os.CopyFS(filepath.Join(dir, "rules"), os.DirFS("../../../rules")); err != nil {
		t.Fatal(err)
	}
	cfg := zooTemplate(t, dir)
	if got, err := knowledgeOn(cfg, env(map[string]string{"ZOO_LEDGER_LABEL": "off", "ZOO_LEDGER_EXPORT": "on"})); err != nil || got != cfg {
		t.Fatalf("label / export knobs changed the config (%v)", err)
	}
	got, err := knowledgeOn(cfg, env(map[string]string{"ZOO_KNOWLEDGE_SHADOW": "on"}))
	if err != nil {
		t.Fatal(err)
	}
	c := loadRendered(t, dir, got)
	if c.KnowledgeRuntime == nil || !c.KnowledgeRuntime.Shadow || len(c.Rules) != 1 {
		t.Errorf("shadow only: %+v %v", c.KnowledgeRuntime, c.Rules)
	}

	for _, ov := range []bool{false, true} {
		k := learnedDir(t, ov)
		got, err := knowledgeOn(cfg, env(map[string]string{"ZOO_KNOWLEDGE_DIR": k}))
		if err != nil {
			t.Fatal(err)
		}
		c := loadRendered(t, dir, got)
		if !c.KnowledgeRuntime.Shadow || len(c.Rules) != 2 || c.Rules[1] != filepath.Join(k, "rules") {
			t.Errorf("dir: %+v %v", c.KnowledgeRuntime, c.Rules)
		}
		if (c.KnowledgeRuntime.Overrides != "") != ov {
			t.Errorf("overrides %q (want present: %v)", c.KnowledgeRuntime.Overrides, ov)
		}
		set, err := c.Knowledge()
		if err != nil {
			t.Fatal(err)
		}
		if e, ok := set.Get("learned-auth"); !ok || e.Status != "shadow" {
			t.Errorf("learned entry %+v", e)
		}
	}

	for _, bad := range []map[string]string{
		{"ZOO_KNOWLEDGE_DIR": learnedDir(t, false), "ZOO_KNOWLEDGE_SHADOW": "off"},
		{"ZOO_KNOWLEDGE_DIR": "relative/k"},
		{"ZOO_KNOWLEDGE_DIR": filepath.Join(dir, "missing")},
		{"ZOO_KNOWLEDGE_SHADOW": "yes"},
		{"ZOO_LEDGER_LABEL": "no"},
		{"ZOO_LEDGER_EXPORT": "1"},
	} {
		if _, err := knowledgeOn(cfg, env(bad)); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if _, err := knowledgeOn(cfg+"knowledge_runtime: {shadow: false}\n", env(map[string]string{"ZOO_KNOWLEDGE_SHADOW": "on"})); err == nil {
		t.Error("a second knowledge_runtime section accepted")
	}
}

func TestCollectOutcomes(t *testing.T) {
	runs := t.TempDir()
	at := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	a := contract.Outcome{Schema: contract.SchemaOutcome, Incident: "inc-1", By: "ai", State: contract.OutcomeResolved, At: at}
	b := contract.Outcome{Schema: contract.SchemaOutcome, Incident: "inc-2", By: "rule", State: contract.OutcomeReportOnly, At: at}
	for i, d := range []string{"r1/a1/c001/sc-x/ledger", "r2/a1/c001/sc-y/ledger", "r3/a2/c001/sc-x/ledger"} {
		o := a
		if i == 1 {
			o = b
		}
		if err := writeOutcome(filepath.Join(runs, d), o); err != nil {
			t.Fatal(err)
		}
	}
	into := filepath.Join(t.TempDir(), "exp")
	n, err := collectOutcomes(into, []string{filepath.Join(runs, "r1"), filepath.Join(runs, "r2"), filepath.Join(runs, "r3")})
	if err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(into, "outcomes", "2026", "inc-1.json")); err != nil {
		t.Error(err)
	}
	// another outcome under the same key is refused
	c := a
	c.State = contract.OutcomeNotEffective
	if err := writeOutcome(filepath.Join(runs, "r4/sc-x/ledger"), c); err != nil {
		t.Fatal(err)
	}
	if _, err := collectOutcomes(into, []string{filepath.Join(runs, "r4")}); err == nil {
		t.Error("a conflicting outcome accepted")
	}
}
