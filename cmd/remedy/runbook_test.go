package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/runbook"
)

func TestRunbookRoutingFromConfig(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "remedy.yaml")
	body := "mode: report-only\nrunbook:\n  repos:\n    - {app: storefront, repo: o/storefront}\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := loadRunbookRouting(p)
	if err != nil {
		t.Fatal(err)
	}
	repo, d, ok := r.Target(runbook.Signature{Category: "observability_gap", App: "storefront", Workload: "api"}, "", "")
	if !ok || repo != "o/storefront" || d != runbook.DefaultDir {
		t.Fatalf("got %q %q %v", repo, d, ok)
	}
	if err := os.WriteFile(p, []byte("runbook:\n  repos: [{app: storefront}]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRunbookRouting(p); err == nil || !strings.Contains(err.Error(), "repo") {
		t.Fatalf("missing repo accepted: %v", err)
	}
	if r, err := loadRunbookRouting(""); err != nil || len(r.Repos) != 0 {
		t.Fatalf("no config: %+v %v", r, err)
	}
}
