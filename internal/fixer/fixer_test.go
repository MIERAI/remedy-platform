package fixer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// plugin writes a shell-script plugin. The script gets the request on stdin; $1-free.
func plugin(t *testing.T, dir, name, script string) {
	t.Helper()
	p := filepath.Join(dir, "remedy-fixer-"+name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A well-behaved fake: capabilities → [set]; apply → writes a.yaml and reports it.
const good = `req=$(cat)
case "$req" in
  *'"op":"capabilities"'*) echo '{"schema":"plugin/v1","ok":true,"ops":["set"]}' ;;
  *) echo "x: 2" > a.yaml; echo '{"schema":"plugin/v1","ok":true,"files_changed":["a.yaml"],"summary":"改了 x"}' ;;
esac
`

func gitRepo(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "a.yaml"), []byte("x: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = d
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return d
}

func change(op string) contract.FixSpec { return contract.FixSpec{Plugin: "fake", Op: op} }

func TestApplyOK(t *testing.T) {
	dir := t.TempDir()
	plugin(t, dir, "fake", good)
	c := New(dir)
	ops, err := c.Capabilities(context.Background(), "fake")
	if err != nil || len(ops) != 1 || ops[0] != "set" {
		t.Fatalf("ops=%v err=%v", ops, err)
	}
	wd := gitRepo(t)
	resp, err := c.Apply(context.Background(), "fake", wd, contract.Target{}, change("set"))
	if err != nil || resp.Summary != "改了 x" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
}

func TestApplyRejects(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name, script, op, want string
	}{
		{"unsupported op", good, "append-example", "does not support"},
		{"bad schema", `cat >/dev/null; echo '{"schema":"plugin/v9","ok":true,"ops":["set"]}'`, "set", "schema"},
		{"plugin error", `req=$(cat); case "$req" in *capabilities*) echo '{"schema":"plugin/v1","ok":true,"ops":["set"]}';; *) echo '{"schema":"plugin/v1","ok":false,"error":"没有这个键"}';; esac`, "set", "没有这个键"},
		{"not json", `cat >/dev/null; echo hello`, "set", "invalid response"},
		{"unknown field", `cat >/dev/null; echo '{"schema":"plugin/v1","ok":true,"ops":["set"],"extra":1}'`, "set", "invalid response"},
		{"unreported change", `req=$(cat); case "$req" in *capabilities*) echo '{"schema":"plugin/v1","ok":true,"ops":["set"]}';; *) echo y > b.yaml; echo x > a.yaml; echo '{"schema":"plugin/v1","ok":true,"files_changed":["a.yaml"],"summary":"s"}';; esac`, "set", "without reporting"},
		{"escape workdir", `req=$(cat); case "$req" in *capabilities*) echo '{"schema":"plugin/v1","ok":true,"ops":["set"]}';; *) echo '{"schema":"plugin/v1","ok":true,"files_changed":["../etc/passwd"],"summary":"s"}';; esac`, "set", "outside workdir"},
		{"no change", `req=$(cat); case "$req" in *capabilities*) echo '{"schema":"plugin/v1","ok":true,"ops":["set"]}';; *) echo '{"schema":"plugin/v1","ok":true,"files_changed":["a.yaml"],"summary":"s"}';; esac`, "set", "changed nothing"},
		{"no summary", `req=$(cat); case "$req" in *capabilities*) echo '{"schema":"plugin/v1","ok":true,"ops":["set"]}';; *) echo x > a.yaml; echo '{"schema":"plugin/v1","ok":true,"files_changed":["a.yaml"]}';; esac`, "set", "no summary"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			plugin(t, dir, "fake", tc.script)
			_, err := New(dir).Apply(ctx, "fake", gitRepo(t), contract.Target{}, change(tc.op))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// "changed nothing" is the sentinel the caller classifies on (an already-applied change is terminal, not retried).
func TestApplyNoChangeIsSentinel(t *testing.T) {
	dir := t.TempDir()
	plugin(t, dir, "fake", `req=$(cat); case "$req" in *capabilities*) echo '{"schema":"plugin/v1","ok":true,"ops":["set"]}';; *) echo '{"schema":"plugin/v1","ok":true,"files_changed":["a.yaml"],"summary":"s"}';; esac`)
	_, err := New(dir).Apply(context.Background(), "fake", gitRepo(t), contract.Target{}, change("set"))
	if !errors.Is(err, ErrNoChange) {
		t.Fatalf("err = %v, want ErrNoChange", err)
	}
}

func TestTimeoutAndMissing(t *testing.T) {
	dir := t.TempDir()
	plugin(t, dir, "slow", "sleep 5\n")
	c := New(dir)
	c.Timeout = 200 * time.Millisecond
	start := time.Now()
	if _, err := c.Capabilities(context.Background(), "slow"); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("timeout not enforced")
	}
	t.Setenv("PATH", dir)
	if _, err := c.Capabilities(context.Background(), "missing"); err == nil {
		t.Fatal("missing plugin must fail")
	}
	if _, err := c.Resolve("../evil"); err == nil {
		t.Fatal("path in plugin name must fail")
	}
	if _, err := c.Apply(context.Background(), "slow", t.TempDir(), contract.Target{}, contract.FixSpec{Plugin: "other", Op: "set"}); err == nil {
		t.Fatal("plugin mismatch must fail")
	}
}
