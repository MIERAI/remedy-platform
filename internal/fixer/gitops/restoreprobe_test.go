package gitops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// A release rewrote the liveness probe (path and timing, in the shared base): restore-probe renders the history and
// writes the last different probe back — for this environment only (its overlay patch), not the base.
func TestRestoreProbeFromHistory(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl: restore-probe renders the history")
	}
	base := "storefront/base/api.yaml"
	good := "livenessProbe: { httpGet: { path: /healthz, port: http }, periodSeconds: 20 }"
	bad := "livenessProbe: { httpGet: { path: /health, port: http }, periodSeconds: 5, failureThreshold: 2 }"
	wd := gitRepo(t, [3]string{base, good, bad})
	files, sum, err := Apply(wd, target("storefront-prod", "api"), contract.FixSpec{Plugin: "gitops", Op: OpRestoreProbe, Fields: fields("probe", "liveness")})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 || strings.Contains(strings.Join(files, ","), "base/") || !strings.Contains(sum, "liveness") {
		t.Fatalf("%v %s", files, sum)
	}
	out := build(t, filepath.Join(wd, "storefront/overlays/prod"))
	if out != "" && (!strings.Contains(out, "path: /healthz") || !strings.Contains(out, "periodSeconds: 20") || !strings.Contains(out, "failureThreshold: 3")) {
		t.Fatalf("render:\n%s", out)
	}
	b, _ := os.ReadFile(filepath.Join(wd, base))
	if !strings.Contains(string(b), bad) {
		t.Fatal("the shared base was edited")
	}
	// never changed: nothing to restore; a bad probe kind: refused
	wd2 := gitRepo(t)
	if _, _, err := Apply(wd2, target("storefront-prod", "api"), contract.FixSpec{Plugin: "gitops", Op: OpRestoreProbe, Fields: fields("probe", "liveness")}); err == nil {
		t.Fatal("restored a probe that never changed")
	}
	if _, _, err := Apply(wd, target("storefront-prod", "api"), contract.FixSpec{Plugin: "gitops", Op: OpRestoreProbe, Fields: fields("probe", "alive")}); err == nil {
		t.Fatal("bad probe kind accepted")
	}
}
