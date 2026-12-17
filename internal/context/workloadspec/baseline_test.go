package workloadspec

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestBaselineAt(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	start := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	git := func(at time.Time, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-C", dir}, args...)...)
		d := at.Format(time.RFC3339)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_AUTHOR_DATE="+d, "GIT_COMMITTER_DATE="+d)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git(start.Add(-time.Hour), "init", "-q", "-b", "main")
	git(start.Add(-time.Hour), "commit", "-q", "--allow-empty", "-m", "first")
	git(start.Add(-30*time.Minute), "commit", "-q", "--allow-empty", "-m", "reset\n\nRemedy-Baseline: shop")
	git(start.Add(-20*time.Minute), "commit", "-q", "--allow-empty", "-m", "reset b\n\nRemedy-Baseline: shop-b") // another environment
	git(start.Add(-10*time.Minute), "commit", "-q", "--allow-empty", "-m", "mentions Remedy-Baseline: shop in prose")
	git(start.Add(10*time.Minute), "commit", "-q", "--allow-empty", "-m", "later\n\nRemedy-Baseline: shop") // after the symptom
	ctx := context.Background()
	m := []string{"Remedy-Baseline: {namespace}"}
	if at, ok := BaselineAt(ctx, dir, "shop", m, start); !ok || !at.Equal(start.Add(-30*time.Minute)) {
		t.Fatalf("shop: %v %v", at, ok)
	}
	if at, ok := BaselineAt(ctx, dir, "shop-b", m, start); !ok || !at.Equal(start.Add(-20*time.Minute)) {
		t.Fatalf("shop-b: %v %v", at, ok)
	}
	if _, ok := BaselineAt(ctx, dir, "other", m, start); ok {
		t.Fatal("other namespace: no baseline")
	}
	if _, ok := BaselineAt(ctx, dir, "shop", nil, start); ok {
		t.Fatal("no markers: no baseline")
	}
	if _, ok := BaselineAt(ctx, t.TempDir(), "shop", m, start); ok {
		t.Fatal("no history: no baseline")
	}
}

func TestApplyBaseline(t *testing.T) {
	start := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	repo := func(lead string) map[string]string {
		return map[string]string{contract.LabelRepoCommit: "0123456789ab", contract.LabelRepoCommitLead: lead,
			contract.LabelRepoCommitSubject: "s", contract.LabelRepoCommitFiles: "f", contract.LabelRepoCommitPaths: "replicas"}
	}
	l := repo("900") // the commit 15 minutes before, the baseline 10 minutes before: the commit is part of the baseline
	applyBaseline(l, start, start.Add(-10*time.Minute))
	if l[contract.LabelRepoCommit] != "none" || l[LabelRepoBaselineLead] != "600" || l[contract.LabelRepoCommitPaths] != "" {
		t.Fatalf("before the baseline: %v", l)
	}
	l = repo("300") // after the baseline: kept
	applyBaseline(l, start, start.Add(-10*time.Minute))
	if l[contract.LabelRepoCommit] != "0123456789ab" || l[contract.LabelRepoCommitPaths] != "replicas" || l[LabelRepoBaselineLead] != "600" {
		t.Fatalf("after the baseline: %v", l)
	}
}

// CutAtBaseline: another workload's commit at or before the target's baseline is none; after it, or without a
// baseline on the target, the labels stay.
func TestCutAtBaseline(t *testing.T) {
	facts := func(lead string) map[string]string {
		return map[string]string{contract.LabelRepoCommit: "abcdef123456", contract.LabelRepoCommitLead: lead,
			contract.LabelRepoCommitSubject: "s", contract.LabelRepoCommitFiles: "f", contract.LabelRepoCommitPaths: "p"}
	}
	target := map[string]string{LabelRepoBaselineLead: "42"}
	if got := CutAtBaseline(facts("267"), target); got[contract.LabelRepoCommit] != "none" || got[contract.LabelRepoCommitPaths] != "" {
		t.Errorf("before the baseline: %v", got)
	}
	if got := CutAtBaseline(facts("30"), target); got[contract.LabelRepoCommit] != "abcdef123456" {
		t.Errorf("after the baseline: %v", got)
	}
	if got := CutAtBaseline(facts("267"), map[string]string{}); got[contract.LabelRepoCommit] != "abcdef123456" {
		t.Errorf("no baseline: %v", got)
	}
	if got := CutAtBaseline(nil, target); got != nil {
		t.Errorf("nil facts: %v", got)
	}
}
