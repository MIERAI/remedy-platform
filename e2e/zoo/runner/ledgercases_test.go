package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/ledger"
)

// ZOO_LEDGER_CASES=on: ledger.cases on in the rendered config; unset leaves it as it is; a bad value is an error.
func TestLedgerCasesKnob(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "rules"), os.DirFS("../../../rules")); err != nil {
		t.Fatal(err)
	}
	cfg := zooTemplate(t, dir)
	if got, err := knowledgeOn(cfg, env(nil)); err != nil || got != cfg {
		t.Fatalf("unset changed the config (%v)", err)
	}
	got, err := knowledgeOn(cfg, env(map[string]string{"ZOO_LEDGER_CASES": "on"}))
	if err != nil {
		t.Fatal(err)
	}
	if c := loadRendered(t, dir, got); !c.Ledger.Cases || c.Ledger.Repo == "" || c.DataClass != "synthetic" {
		t.Errorf("ledger %+v data_class %q", c.Ledger, c.DataClass)
	}
	if _, err := knowledgeOn(cfg, env(map[string]string{"ZOO_LEDGER_CASES": "yes"})); err == nil {
		t.Error("bad value accepted")
	}
	if _, err := knowledgeOn(got, env(map[string]string{"ZOO_LEDGER_CASES": "on"})); err == nil {
		t.Error("cases set twice")
	}
}

// A case recorded with an outcome on an open ledger PR is exported next to it and collected into cases/.
func TestExportAndCollectCases(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	l := ledger.New(localgit.New(), repo)
	at := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	o := contract.Outcome{Schema: contract.SchemaOutcome, Incident: "inc-1", Category: "scheduling_failure", By: "ai", State: contract.OutcomeResolved, At: at}
	c := &contract.Case{Schema: contract.SchemaCase, ID: "inc-1", Symptom: contract.Symptom{Kind: "pod-not-ready",
		Labels: map[string]string{"remedy_k8s_pending": "1"}, Annotations: map[string]string{ledger.AnnotationDataClass: "synthetic"}}}
	if _, err := l.RecordOutcome(ctx, o, c); err != nil {
		t.Fatal(err)
	}
	o2 := contract.Outcome{Schema: contract.SchemaOutcome, Incident: "inc-2", By: "rule", State: contract.OutcomeReportOnly, At: at}
	if _, err := l.RecordOutcome(ctx, o2, nil); err != nil {
		t.Fatal(err)
	}
	es, err := l.Entries(ctx)
	if err != nil || len(es) != 2 {
		t.Fatalf("%+v %v", es, err)
	}
	runs := t.TempDir()
	out := filepath.Join(runs, "r1", "a1", "c001", "sc-x", "ledger")
	for _, e := range es {
		if err := writeOutcome(out, e.Outcome); err != nil {
			t.Fatal(err)
		}
		if err := exportCase(ctx, repo, out, e); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "cases", "scheduling_failure", "inc-1.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "cases", "uncategorized")); err == nil {
		t.Error("a case exported for an outcome recorded without one")
	}
	into := filepath.Join(t.TempDir(), "exp")
	n, err := collectOutcomes(into, []string{filepath.Join(runs, "r1")})
	if err != nil || n != 3 {
		t.Fatalf("%d %v", n, err)
	}
	b, err := os.ReadFile(filepath.Join(into, "cases", "scheduling_failure", "inc-1.json"))
	if err != nil || len(b) == 0 {
		t.Fatal(err)
	}
	// the same again: nothing new; a different case under the same path: refused
	if n, err := collectOutcomes(into, []string{filepath.Join(runs, "r1")}); err != nil || n != 0 {
		t.Fatalf("again: %d %v", n, err)
	}
	other := filepath.Join(runs, "r2", "sc-x", "ledger", "cases", "scheduling_failure")
	os.MkdirAll(other, 0o755)
	os.WriteFile(filepath.Join(other, "inc-1.json"), []byte(`{"schema":"case/v1","id":"inc-1","symptom":{},"recorded":{},"expect":{}}`), 0o644)
	if _, err := collectOutcomes(into, []string{filepath.Join(runs, "r2")}); err == nil {
		t.Error("a conflicting case accepted")
	}
	os.WriteFile(filepath.Join(other, "inc-1.json"), []byte(`{"schema":"case/v1","id":"inc-9","symptom":{},"recorded":{},"expect":{}}`), 0o644)
	if _, err := collectOutcomes(t.TempDir(), []string{filepath.Join(runs, "r2")}); err == nil {
		t.Error("a case whose id differs from its file name accepted")
	}
}
