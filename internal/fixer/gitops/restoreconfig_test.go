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

// A release changed an init container (command and image): restore-config with init: true writes the previous ones under
// initContainers[migrate] for this environment; an init container that never changed is refused.
func TestRestoreConfigInitContainer(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl: restore-config renders the history")
	}
	base := "storefront/base/api.yaml"
	anchor := "      containers:\n"
	good := "      initContainers:\n        - { name: migrate, image: ghcr.io/example/migrate:1, command: [migrate, up] }\n" + anchor
	bad := "      initContainers:\n        - { name: migrate, image: ghcr.io/example/migrate:2, command: [migrate, upp] }\n" + anchor
	op := contract.FixSpec{Plugin: "gitops", Op: OpRestoreConfig, Fields: fields("container", "migrate", "init", true)}
	wd := gitRepo(t, [3]string{base, anchor, good}, [3]string{base, good, bad})
	files, sum, err := Apply(wd, target("storefront-prod", "api"), op)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 || strings.Contains(strings.Join(files, ","), "base/") || !strings.Contains(sum, "command") || !strings.Contains(sum, "image") {
		t.Fatalf("%v %s", files, sum)
	}
	if out := build(t, filepath.Join(wd, "storefront/overlays/prod")); out != "" {
		if !strings.Contains(out, "image: ghcr.io/example/migrate:1") || !strings.Contains(out, "- up") || strings.Contains(out, "upp") {
			t.Fatalf("render:\n%s", out)
		}
	}
	// negative: the init container is in the first commit and never changed
	never := workdir(t)
	b, _ := os.ReadFile(filepath.Join(never, base))
	_ = os.WriteFile(filepath.Join(never, base), []byte(strings.Replace(string(b), anchor, good, 1)), 0o644)
	gitInit(t, never)
	if _, _, err := Apply(never, target("storefront-prod", "api"), op); err == nil || !strings.Contains(err.Error(), "一直是现在的样子") {
		t.Fatalf("never changed: %v", err)
	}
}

// A release pointed a volume at another ConfigMap: restore-config puts the previous reference back.
func TestRestoreConfigVolumeRef(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl: restore-config renders the history")
	}
	base := "storefront/base/api.yaml"
	wd := gitRepo(t, [3]string{base, "configMap: { name: storefront-faults, optional: true }", "configMap: { name: storefront-faults-v2, optional: true }"})
	_, sum, err := Apply(wd, target("storefront-prod", "api"), contract.FixSpec{Plugin: "gitops", Op: OpRestoreConfig, Fields: fields()})
	if err != nil || !strings.Contains(sum, "volume faults configMap") {
		t.Fatalf("%v %s", err, sum)
	}
	if out := build(t, filepath.Join(wd, "storefront/overlays/prod")); out != "" && (!strings.Contains(out, "name: storefront-faults\n") || strings.Contains(out, "storefront-faults-v2")) {
		t.Fatalf("render:\n%s", out)
	}
}
