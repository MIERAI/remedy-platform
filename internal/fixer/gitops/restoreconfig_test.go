package gitops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// A release changed an env value of api in the shared base: restore-config writes the previous value for this
// environment only; an env variable the release added, or no change at all, is refused.
func TestRestoreConfigFromHistory(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl: restore-config renders the history")
	}
	base := "storefront/base/api.yaml"
	good := "env: [{ name: FAULTS_DIR, value: /etc/faults }]"
	bad := "env: [{ name: FAULTS_DIR, value: /etc/nowhere }]"
	wd := gitRepo(t, [3]string{base, good, bad})
	files, sum, err := Apply(wd, target("storefront-prod", "api"), contract.FixSpec{Plugin: "gitops", Op: OpRestoreConfig, Fields: fields()})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 || strings.Contains(strings.Join(files, ","), "base/") || !strings.Contains(sum, "env FAULTS_DIR") {
		t.Fatalf("%v %s", files, sum)
	}
	if out := build(t, filepath.Join(wd, "storefront/overlays/prod")); out != "" && !strings.Contains(out, "value: /etc/faults") {
		t.Fatalf("render:\n%s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(wd, base)); !strings.Contains(string(b), bad) {
		t.Fatal("the shared base was edited")
	}
	// negative: the release ADDED a variable (removing it is a human change); nothing changed at all
	added := gitRepo(t, [3]string{base, good, "env: [{ name: FAULTS_DIR, value: /etc/faults }, { name: MODE, value: broken }]"})
	if _, _, err := Apply(added, target("storefront-prod", "api"), contract.FixSpec{Plugin: "gitops", Op: OpRestoreConfig, Fields: fields()}); err == nil || !strings.Contains(err.Error(), "MODE") {
		t.Fatalf("added variable: %v", err)
	}
	if _, _, err := Apply(gitRepo(t), target("storefront-prod", "api"), contract.FixSpec{Plugin: "gitops", Op: OpRestoreConfig, Fields: fields()}); err == nil {
		t.Fatal("restored a configuration that never changed")
	}
}
