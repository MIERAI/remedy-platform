package main

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// A ref of the controller's repo reaches a machine's checkout that lacks it: check says missing, the bundle is
// shipped, the check then says have.
func TestShipRef(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	gitT(t, src, "init", "-q")
	gitT(t, src, "commit", "-q", "--allow-empty", "-m", "one")
	gitT(t, src, "commit", "-q", "--allow-empty", "-m", "two")
	ref := gitT(t, src, "rev-parse", "HEAD")
	gitT(t, dst, "init", "-q")
	m := &Machine{Label: "far", Repo: dst}
	ctx := context.Background()
	tr := shellTransport{}
	out, err := tr.Run(ctx, m, RefCheckScript(m, ref))
	if err != nil || !strings.Contains(out, "ref=missing") {
		t.Fatalf("check before: %v %q", err, out)
	}
	b, err := bundleRef(ctx, src, ref)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := tr.Run(ctx, m, RefShipScript(m, ref, b)); err != nil || !strings.Contains(out, "ref=shipped") {
		t.Fatalf("ship: %v %q", err, out)
	}
	if out, err := tr.Run(ctx, m, RefCheckScript(m, ref)); err != nil || !strings.Contains(out, "ref=have") {
		t.Fatalf("check after: %v %q", err, out)
	}
	if got := gitT(t, src, "for-each-ref", "refs/zq-ship"); got != "" {
		t.Errorf("ship ref left in the source repo: %s", got)
	}
	if _, err := bundleRef(ctx, src, "main"); err == nil {
		t.Error("a moving name must be refused")
	}
}

// ensureRef asks the machine once per (machine, ref); a machine without ssh is the controller's own and not asked.
func TestEnsureRefCaches(t *testing.T) {
	calls := 0
	e := &Engine{cfg: &Config{}, refOK: map[string]bool{}, logf: func(string, ...any) {}}
	e.tr = transportFunc(func(_ context.Context, _ *Machine, s string) (string, error) {
		calls++
		return "ref=have\n", nil
	})
	far := &Machine{Label: "far", SSH: "far", Repo: "~/r"}
	for i := 0; i < 3; i++ {
		if !e.ensureRef(context.Background(), far, "0123456789abcdef") {
			t.Fatal("ensureRef false")
		}
	}
	if calls != 1 {
		t.Errorf("%d checks, want 1", calls)
	}
	if !e.ensureRef(context.Background(), &Machine{Label: "here"}, "0123456789abcdef") || calls != 1 {
		t.Error("the local machine must not be checked")
	}
}

type transportFunc func(context.Context, *Machine, string) (string, error)

func (f transportFunc) Run(ctx context.Context, m *Machine, s string) (string, error) { return f(ctx, m, s) }
