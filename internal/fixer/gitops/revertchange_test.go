package gitops

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func revertChangeSpec(kv ...any) contract.FixSpec {
	return contract.FixSpec{Plugin: "gitops", Op: OpRevertChange, Fields: fields(kv...)}
}

const apiEnvGood = "env: [{ name: FAULTS_DIR, value: /etc/faults }]"

// A release changed one env value of api (a runtime configuration value): revert-change finds that commit in the
// history (a later commit that does not change api is skipped) and undoes it.
func TestRevertChangeFromHistory(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl: revert-change renders the history")
	}
	base := "storefront/base/api.yaml"
	wd := gitRepo(t,
		[3]string{base, apiEnvGood, "env: [{ name: FAULTS_DIR, value: /etc/faults }, { name: TX_TIMEOUT, value: \"1s\" }]"},
		[3]string{"storefront/app.yaml", "", "# unrelated note\n"}, // a later commit that renders api the same
	)
	files, sum, err := Apply(wd, target("storefront-prod", "api"), revertChangeSpec(ProposalField, "p1"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(files, ",") != base || !strings.Contains(sum, "release a") {
		t.Fatalf("%v %s", files, sum)
	}
	b, _ := os.ReadFile(filepath.Join(wd, base))
	if !strings.Contains(string(b), apiEnvGood) || strings.Contains(string(b), "TX_TIMEOUT") {
		t.Fatalf("not reverted:\n%s", b)
	}
}

func TestRevertChangeRefusals(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl: revert-change renders the history")
	}
	tgt := target("storefront-prod", "api")
	// never changed
	if _, _, err := Apply(gitRepo(t), tgt, revertChangeSpec()); err == nil {
		t.Error("reverted a workload that never changed")
	}
	// values are never taken
	if _, _, err := Apply(gitRepo(t), tgt, revertChangeSpec("container", "api")); err == nil {
		t.Error("accepted a field")
	}
	// one commit that also changes web: not only api's change
	wd := gitRepo(t)
	edit := func(file, old, new string) {
		p := filepath.Join(wd, file)
		b, _ := os.ReadFile(p)
		if !strings.Contains(string(b), old) {
			t.Fatalf("%s lacks %q", file, old)
		}
		os.WriteFile(p, []byte(strings.Replace(string(b), old, new, 1)), 0o644)
	}
	edit("storefront/base/api.yaml", apiEnvGood, "env: [{ name: FAULTS_DIR, value: /tmp }]")
	edit("storefront/base/web.yaml", "replicas: 2", "replicas: 3")
	gitCommit(t, wd, "two workloads")
	if _, _, err := Apply(wd, tgt, revertChangeSpec()); err == nil || !strings.Contains(err.Error(), "web") {
		t.Errorf("a commit changing web too: %v", err)
	}
	// a change the platform wrote (remedy marker): not this op's job
	wd2 := gitRepo(t, [3]string{"storefront/base/api.yaml", apiEnvGood, "env: [{ name: FAULTS_DIR, value: /tmp }] # remedy: p0"})
	if _, _, err := Apply(wd2, tgt, revertChangeSpec()); err == nil || !strings.Contains(err.Error(), "平台自己写的") {
		t.Errorf("a platform-written commit: %v", err)
	}
}

func gitCommit(t *testing.T, wd, msg string) {
	t.Helper()
	cmd := exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-C", wd, "commit", "-q", "-am", msg)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
}
