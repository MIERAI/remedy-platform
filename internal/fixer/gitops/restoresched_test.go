package gitops

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// A release changed the pods' nodeSelector and dropped a toleration in the shared base: restore-scheduling writes the
// previous constraints for this environment only.
func TestRestoreSchedulingFromHistory(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl: restore-scheduling renders the history")
	}
	base := "storefront/base/api.yaml"
	anchor := "      imagePullSecrets: [{ name: ghcr-pull }]\n"
	good := anchor + "      nodeSelector: { pool: general }\n      tolerations: [{ key: dedicated, operator: Equal, value: shop, effect: NoSchedule }]\n"
	bad := anchor + "      nodeSelector: { pool: gpu }\n"
	op := contract.FixSpec{Plugin: "gitops", Op: OpRestoreScheduling, Fields: fields()}
	wd := gitRepo(t, [3]string{base, anchor, good}, [3]string{base, good, bad})
	files, sum, err := Apply(wd, target("storefront-prod", "api"), op)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 || strings.Contains(strings.Join(files, ","), "base/") || !strings.Contains(sum, "nodeSelector pool") || !strings.Contains(sum, "tolerations") {
		t.Fatalf("%v %s", files, sum)
	}
	if out := build(t, filepath.Join(wd, "storefront/overlays/prod")); out != "" {
		if !strings.Contains(out, "pool: general") || !strings.Contains(out, "key: dedicated") || strings.Contains(out, "pool: gpu") {
			t.Fatalf("render:\n%s", out)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(wd, base)); !strings.Contains(string(b), "pool: gpu") {
		t.Fatal("the shared base was edited")
	}
	// negative: the constraints never changed in the history → nothing to restore (the cause is elsewhere)
	never := workdir(t) // the constraints are in the first commit already; later commits touch other things
	b, _ := os.ReadFile(filepath.Join(never, base))
	_ = os.WriteFile(filepath.Join(never, base), []byte(strings.Replace(string(b), anchor, good, 1)), 0o644)
	gitInit(t, never)
	if _, _, err := Apply(never, target("storefront-prod", "api"), op); err == nil || !strings.Contains(err.Error(), "一直是现在的样子") {
		t.Fatalf("never changed: %v", err)
	}
	// negative: the release ADDED a nodeSelector key (removing it is a human change)
	added := gitRepo(t, [3]string{base, anchor, good}, [3]string{base, "{ pool: general }", "{ pool: general, zone: z9 }"})
	if _, _, err := Apply(added, target("storefront-prod", "api"), op); err == nil || !strings.Contains(err.Error(), "zone") {
		t.Fatalf("added key: %v", err)
	}
}

// gitInit: the working copy as it is, committed as one fixture commit plus an unrelated second commit.
func gitInit(t *testing.T, wd string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-C", wd}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("add", "-A")
	run("commit", "-q", "-m", "fixture")
	run("commit", "-q", "--allow-empty", "-m", "unrelated")
}
