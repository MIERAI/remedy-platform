package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
)

func gitT(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// reset rolls the gitops repo back and the remedy/* branches go; the PR metadata of the branches that are gone is
// removed with them, the metadata of a branch that still exists stays, and doing it twice changes nothing (the queue's
// batch prologue has done the same before the runner starts)
func TestResetPrunesStalePRMeta(t *testing.T) {
	ctx := context.Background()
	work, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(work, "gitops")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.yaml"), []byte("x: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-qm", "baseline")
	gitT(t, repo, "tag", "baseline")

	f := localgit.New()
	open := func(branch string) {
		wd, err := f.Checkout(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(wd)
		if err := os.WriteFile(filepath.Join(wd, "a.yaml"), []byte("x: 2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Open(ctx, repo, branch, "t", "b", wd); err != nil {
			t.Fatal(err)
		}
	}
	open("remedy/stale-one")
	open("remedy/kept-two")
	gitT(t, repo, "branch", "-D", "remedy/stale-one")

	r := &runner{work: work, gitMu: &sync.Mutex{}}
	r.pruneStalePRMeta(ctx)
	if _, err := f.Show(ctx, repo, "remedy/stale-one"); err == nil {
		t.Fatal("stale metadata still there")
	}
	if m, err := f.Show(ctx, repo, "remedy/kept-two"); err != nil || m.State != "open" {
		t.Fatalf("metadata of an existing branch: %+v %v", m, err)
	}
	r.pruneStalePRMeta(ctx) // idempotent
	if prs, _ := f.List(ctx, repo); len(prs) != 1 {
		t.Fatalf("prs = %d", len(prs))
	}
}
