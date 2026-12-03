package localgit

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// NewTestRepo creates a non-bare repo with one commit on main containing files.
func newTestRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := git(ctx, dir, "init", "--quiet", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := git(ctx, dir, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, dir, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "--quiet", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	return dir
}

func openOne(t *testing.T, f *Forge, repo, branch string) {
	t.Helper()
	ctx := context.Background()
	wd, err := f.Checkout(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(wd)
	if err := os.WriteFile(filepath.Join(wd, "a.yaml"), []byte("x: 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pr, err := f.Open(ctx, repo, branch, "标题", "正文", wd)
	if err != nil {
		t.Fatal(err)
	}
	if pr.State != "open" || pr.ID != branch || pr.Branch != branch {
		t.Fatalf("pr = %+v", pr)
	}
}

func TestOpenCommentMerge(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	ctx := context.Background()
	repo := newTestRepo(t, map[string]string{"a.yaml": "x: 1\n"})
	f := New()
	br := "remedy/hotspot-inventory.adjust-stock-0123abcd"
	openOne(t, f, repo, br)

	// Opening again while open fails.
	wd, _ := f.Checkout(ctx, repo)
	os.WriteFile(filepath.Join(wd, "a.yaml"), []byte("x: 3\n"), 0o644)
	if _, err := f.Open(ctx, repo, br, "t", "b", wd); err == nil {
		t.Fatal("second open on an open branch must fail")
	}
	os.RemoveAll(wd)

	if err := f.Comment(ctx, repo, br, "证据更新"); err != nil {
		t.Fatal(err)
	}
	m, err := f.Show(ctx, repo, br)
	if err != nil || len(m.Comments) != 1 || m.Title != "标题" {
		t.Fatalf("meta = %+v, %v", m, err)
	}
	got, err := f.FindByBranch(ctx, repo, br)
	if err != nil || got == nil || got.State != "open" {
		t.Fatalf("find = %+v, %v", got, err)
	}
	if none, err := f.FindByBranch(ctx, repo, "remedy/none"); err != nil || none != nil {
		t.Fatalf("find none = %+v, %v", none, err)
	}

	// The human fills a field, then merges.
	if err := f.Edit(ctx, repo, br, "a.yaml", "x: 42\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Merge(ctx, repo, br); err != nil {
		t.Fatal(err)
	}
	pr, err := f.Get(ctx, repo, br)
	if err != nil || pr.State != "merged" || pr.MergedAt == nil {
		t.Fatalf("after merge: %+v, %v", pr, err)
	}
	b, _ := os.ReadFile(filepath.Join(repo, "a.yaml"))
	if string(b) != "x: 42\n" {
		t.Fatalf("merged content = %q", b)
	}
	list, err := f.List(ctx, repo)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}
}

func TestMergedByPlainGitIsDetected(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t, map[string]string{"a.yaml": "x: 1\n"})
	f := New()
	br := "remedy/a"
	openOne(t, f, repo, br)
	if _, err := git(ctx, repo, "-c", "user.name=t", "-c", "user.email=t@t", "merge", "--quiet", "--ff-only", br); err != nil {
		t.Fatal(err)
	}
	pr, err := f.Get(ctx, repo, br)
	if err != nil || pr.State != "merged" {
		t.Fatalf("pr = %+v, %v", pr, err)
	}
}

func TestCloseAndReopen(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t, map[string]string{"a.yaml": "x: 1\n"})
	f := New()
	br := "remedy/b"
	openOne(t, f, repo, br)
	if err := f.Close(ctx, repo, br, "这里本来就这样"); err != nil {
		t.Fatal(err)
	}
	pr, _ := f.Get(ctx, repo, br)
	if pr.State != "closed" || pr.Reason != "这里本来就这样" || pr.ClosedAt == nil {
		t.Fatalf("pr = %+v", pr)
	}
	if err := f.Merge(ctx, repo, br); err == nil {
		t.Fatal("merging a closed PR must fail")
	}
	openOne(t, f, repo, br) // proposed again later: replaces the branch, keeps history
	m, _ := f.Show(ctx, repo, br)
	if m.State != "open" || len(m.History) != 1 || m.History[0].State != "closed" {
		t.Fatalf("meta = %+v", m)
	}
}

func TestOpenFailureLeavesNothing(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t, map[string]string{"a.yaml": "x: 1\n"})
	f := New()
	wd, _ := f.Checkout(ctx, repo)
	defer os.RemoveAll(wd)
	// no changes → error, no branch
	if _, err := f.Open(ctx, repo, "remedy/c", "t", "b", wd); err == nil {
		t.Fatal("open without changes must fail")
	}
	out, _ := git(ctx, repo, "branch", "--list", "remedy/*")
	if strings.TrimSpace(out) != "" {
		t.Fatalf("branch left behind: %q", out)
	}
	if _, err := f.Checkout(ctx, "relative/path"); err == nil {
		t.Fatal("relative repo id must fail")
	}
}

func TestCommitDefault(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t, map[string]string{"a.json": "{}\n"})
	f := New()
	if err := f.CommitDefault(ctx, repo, "../x", "", "m"); err == nil {
		t.Fatal("path outside the repo accepted")
	}
	if err := f.CommitDefault(ctx, repo, "o/b.json", "{\"x\":1}\n", "label: b"); err != nil {
		t.Fatal(err)
	}
	if msg, _ := git(ctx, repo, "log", "-1", "--format=%s"); msg != "label: b" {
		t.Fatalf("last commit %q", msg)
	}
	// Same content again: no commit, no error.
	if err := f.CommitDefault(ctx, repo, "o/b.json", "{\"x\":1}\n", "label: b again"); err != nil {
		t.Fatal(err)
	}
	if msg, _ := git(ctx, repo, "log", "-1", "--format=%s"); msg != "label: b" {
		t.Fatalf("empty commit made: %q", msg)
	}
	// A dirty worktree is refused.
	os.WriteFile(filepath.Join(repo, "a.json"), []byte("dirty\n"), 0o644)
	if err := f.CommitDefault(ctx, repo, "o/b.json", "{}\n", "m"); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("dirty: %v", err)
	}
}
