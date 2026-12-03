package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
)

func TestPRCommand(t *testing.T) {
	ctx := context.Background()
	repo, _ := filepath.EvalSymlinks(t.TempDir())
	os.WriteFile(filepath.Join(repo, "a.yaml"), []byte("x: 1\n"), 0o644)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	f := localgit.New()
	open := func(branch string) {
		wd, err := f.Checkout(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(wd)
		os.WriteFile(filepath.Join(wd, "a.yaml"), []byte("x: 待确认\n"), 0o644)
		if _, err := f.Open(ctx, repo, branch, "标题 "+branch, "正文", wd); err != nil {
			t.Fatal(err)
		}
	}
	open("remedy/a")
	open("remedy/b")
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := runPR(ctx, &out, args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}
	if s := run("list", repo); !strings.Contains(s, "remedy/a") || !strings.Contains(s, "remedy/b") {
		t.Fatalf("list:\n%s", s)
	}
	if s := run("show", repo, "remedy/a"); !strings.Contains(s, "正文") || !strings.Contains(s, "状态: open") {
		t.Fatalf("show:\n%s", s)
	}
	content := filepath.Join(t.TempDir(), "filled.yaml")
	os.WriteFile(content, []byte("x: 42\n"), 0o644)
	run("edit", repo, "remedy/a", "a.yaml", content)
	run("merge", repo, "remedy/a")
	if b, _ := os.ReadFile(filepath.Join(repo, "a.yaml")); string(b) != "x: 42\n" {
		t.Fatalf("merged = %q", b)
	}
	var out bytes.Buffer
	if err := runPR(ctx, &out, []string{"close", repo, "remedy/b"}); err == nil {
		t.Fatal("close without a reason must fail")
	}
	run("close", repo, "remedy/b", "不需要")
	if s := run("list", repo); !strings.Contains(s, "merged  remedy/a") || !strings.Contains(s, "closed  remedy/b") {
		t.Fatalf("list after:\n%s", s)
	}
	if err := runPR(ctx, &out, []string{"bogus", repo}); err == nil {
		t.Fatal("unknown subcommand accepted")
	}
}
