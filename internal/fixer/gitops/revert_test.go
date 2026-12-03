package gitops

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@localhost", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return string(out)
}

func TestRevertUndoesTheMarkedCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "patch.yaml")
	write := func(s string) {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitT(t, dir, "init", "-q", "-b", "main")
	write("limits:\n  memory: 64Mi\na: 1\nb: 2\nc: 3\nd: 4\ne: 5\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-qm", "base")
	write("limits:\n  memory: 32Mi  # remedy: resource_limit/worker/ab12\na: 1\nb: 2\nc: 3\nd: 4\ne: 5\n")
	gitT(t, dir, "commit", "-qam", "the fix")
	write("limits:\n  memory: 32Mi  # remedy: resource_limit/worker/ab12\na: 1\nb: 2\nc: 3\nd: 4\ne: 5\nother: 1\n")
	gitT(t, dir, "commit", "-qam", "unrelated later change")

	files, sum, err := Apply(dir, contract.Target{Namespace: "x", Name: "worker"},
		contract.FixSpec{Plugin: "gitops", Op: OpRevert, Fields: map[string]any{RevertField: "resource_limit/worker/ab12"}})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if len(files) != 1 || files[0] != "patch.yaml" || string(b) != "limits:\n  memory: 64Mi\na: 1\nb: 2\nc: 3\nd: 4\ne: 5\nother: 1\n" || !strings.Contains(sum, "resource_limit/worker/ab12") {
		t.Fatalf("%v %q %s", files, b, sum)
	}
	// once reverted (marker gone): refused, nothing to undo
	gitT(t, dir, "commit", "-qm", "revert")
	if _, _, err := Apply(dir, contract.Target{}, contract.FixSpec{Plugin: "gitops", Op: OpRevert, Fields: map[string]any{RevertField: "resource_limit/worker/ab12"}}); err == nil {
		t.Fatal("reverted twice")
	}
	// bad ids and extra fields are refused
	for _, f := range []map[string]any{{RevertField: "x; rm -rf"}, {RevertField: "a", "path": "b"}} {
		if _, _, err := Apply(dir, contract.Target{}, contract.FixSpec{Plugin: "gitops", Op: OpRevert, Fields: f}); err == nil {
			t.Fatalf("accepted %v", f)
		}
	}
}
