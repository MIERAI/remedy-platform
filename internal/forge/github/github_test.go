package github

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

type call struct {
	dir   string
	stdin string
	cmd   string
}

// fake records every command and answers by prefix match.
type fake struct {
	calls   []call
	answers map[string]string // command prefix → stdout
	fail    map[string]bool   // command prefix → error
}

func (f *fake) Run(_ context.Context, dir string, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call{dir, string(stdin), cmd})
	for p := range f.fail {
		if strings.HasPrefix(cmd, p) {
			return nil, errors.New("boom: " + p)
		}
	}
	best := ""
	for p := range f.answers {
		if strings.HasPrefix(cmd, p) && len(p) > len(best) {
			best = p
		}
	}
	if best != "" {
		return []byte(f.answers[best]), nil
	}
	return nil, nil
}

func (f *fake) has(t *testing.T, prefix string) call {
	t.Helper()
	for _, c := range f.calls {
		if strings.HasPrefix(c.cmd, prefix) {
			return c
		}
	}
	t.Fatalf("no call %q in:\n%v", prefix, f.calls)
	return call{}
}

func newForge(f *fake) *Forge {
	g := New()
	g.Run = f
	return g
}

func TestOpen(t *testing.T) {
	f := &fake{answers: map[string]string{
		"gh repo view o/r": "main\n",
		"gh pr create":     "Creating pull request...\nhttps://github.com/o/r/pull/42\n",
	}}
	pr, err := newForge(f).Open(context.Background(), "o/r", "remedy/x", "标题", "正文", "/wd")
	if err != nil {
		t.Fatal(err)
	}
	if pr.ID != "42" || pr.URL != "https://github.com/o/r/pull/42" || pr.State != "open" || pr.Branch != "remedy/x" {
		t.Fatalf("pr = %+v", pr)
	}
	c := f.has(t, "gh pr create --repo o/r --base main --head remedy/x --title 标题 --body-file -")
	if c.stdin != "正文" || c.dir != "/wd" {
		t.Fatalf("create call = %+v", c)
	}
	f.has(t, "git -c core.hooksPath=/dev/null -c commit.gpgsign=false push --quiet --force origin HEAD:refs/heads/remedy/x")
}

// OpenDraft: the same call with --draft (the accuracy gate's cold-start PRs).
func TestOpenDraft(t *testing.T) {
	f := &fake{answers: map[string]string{
		"gh repo view o/r": "main\n",
		"gh pr create":     "https://github.com/o/r/pull/43\n",
	}}
	pr, err := newForge(f).OpenDraft(context.Background(), "o/r", "remedy/x", "标题", "正文", "/wd")
	if err != nil || pr.ID != "43" {
		t.Fatalf("pr = %+v %v", pr, err)
	}
	f.has(t, "gh pr create --repo o/r --base main --head remedy/x --title 标题 --body-file - --draft")
}

func TestOpenFailureDeletesBranch(t *testing.T) {
	f := &fake{answers: map[string]string{"gh repo view": "main"}, fail: map[string]bool{"gh pr create": true}}
	if _, err := newForge(f).Open(context.Background(), "o/r", "remedy/x", "t", "b", "/wd"); err == nil {
		t.Fatal("want error")
	}
	f.has(t, "git -c core.hooksPath=/dev/null -c commit.gpgsign=false push --quiet origin --delete remedy/x")
}

func TestGetAndFind(t *testing.T) {
	f := &fake{answers: map[string]string{
		"gh pr view 7 --repo o/r":               `{"number":7,"url":"u7","state":"CLOSED","headRefName":"remedy/a","closedAt":"2026-12-16T01:00:00Z","comments":[{"body":"a"},{"body":"这里本来就这样"}]}`,
		"gh pr list --repo o/r --head remedy/a": `[{"number":3,"state":"CLOSED","headRefName":"remedy/a"},{"number":7,"state":"MERGED","headRefName":"remedy/a","mergedAt":"2026-12-16T01:00:00Z"},{"number":9,"state":"OPEN","headRefName":"remedy/a-other"}]`,
		"gh pr list --repo o/r --head remedy/b": `[{"number":5,"state":"CLOSED","headRefName":"remedy/b"},{"number":8,"state":"OPEN","headRefName":"remedy/b","url":"u8"}]`,
		"gh pr list --repo o/r --head remedy/c": `[]`,
	}}
	g := newForge(f)
	ctx := context.Background()
	pr, err := g.Get(ctx, "o/r", "7")
	if err != nil || pr.State != "closed" || pr.Reason != "这里本来就这样" || pr.ClosedAt == nil {
		t.Fatalf("get = %+v, %v", pr, err)
	}
	p, err := g.FindByBranch(ctx, "o/r", "remedy/a")
	if err != nil || p == nil || p.ID != "7" || p.State != "merged" || p.MergedAt == nil {
		t.Fatalf("find a = %+v, %v", p, err)
	}
	p, _ = g.FindByBranch(ctx, "o/r", "remedy/b")
	if p == nil || p.ID != "8" || p.State != "open" {
		t.Fatalf("find b = %+v", p)
	}
	if p, err := g.FindByBranch(ctx, "o/r", "remedy/c"); p != nil || err != nil {
		t.Fatalf("find c = %+v, %v", p, err)
	}
	if _, err := g.Get(ctx, "o/r", "x"); err == nil {
		t.Fatal("non-numeric id accepted")
	}
	if _, err := g.Get(ctx, "not a repo", "1"); err == nil {
		t.Fatal("bad repo accepted")
	}
}

func TestCommentAndCheckout(t *testing.T) {
	f := &fake{}
	g := newForge(f)
	g.TempDir = t.TempDir()
	if err := g.Comment(context.Background(), "o/r", "4", "证据更新"); err != nil {
		t.Fatal(err)
	}
	if c := f.has(t, "gh pr comment 4 --repo o/r --body-file -"); c.stdin != "证据更新" {
		t.Fatalf("stdin = %q", c.stdin)
	}
	dir, err := g.Checkout(context.Background(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	f.has(t, "gh repo clone o/r "+dir+" -- --depth=1")
	f.fail = map[string]bool{"gh repo clone": true}
	if _, err := g.Checkout(context.Background(), "o/r"); err == nil {
		t.Fatal("want error")
	}
	entries, _ := os.ReadDir(g.TempDir)
	if len(entries) != 1 { // the failed checkout removed its dir
		t.Fatalf("temp entries = %d", len(entries))
	}
}

func TestPushReadFileTrailer(t *testing.T) {
	f := &fake{answers: map[string]string{"gh api -H Accept: application/vnd.github.raw repos/o/r/contents/docs/a.md?ref=remedy/x": "body"}}
	g := newForge(f)
	g.Trailer = "Co-Authored-By: X <x@example.com>"
	if err := g.Push(context.Background(), "o/r", "remedy/x", "t", "/wd"); err != nil {
		t.Fatal(err)
	}
	f.has(t, "git -c core.hooksPath=/dev/null -c commit.gpgsign=false -c user.name=remedy-platform -c user.email=remedy-platform@users.noreply.github.com commit --quiet -m t\n\nCo-Authored-By: X <x@example.com>")
	f.has(t, "git -c core.hooksPath=/dev/null -c commit.gpgsign=false push --quiet --force origin HEAD:refs/heads/remedy/x")
	if err := g.Push(context.Background(), "o/r", "main", "t", "/wd"); err == nil {
		t.Fatal("pushed to a branch that is not the platform's")
	}
	b, err := g.ReadFile(context.Background(), "o/r", "remedy/x", "docs/a.md")
	if err != nil || string(b) != "body" {
		t.Fatalf("%q %v", b, err)
	}
	f.fail = map[string]bool{"gh api": true}
	if _, err := g.ReadFile(context.Background(), "o/r", "remedy/x", "docs/a.md"); err == nil {
		t.Fatal("error swallowed")
	}
	if _, err := g.ReadFile(context.Background(), "o/r", "remedy/x", "../x"); err == nil {
		t.Fatal("bad path")
	}
}
