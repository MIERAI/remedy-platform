package gitops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestResync(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl: resync renders the environment to check the object")
	}
	wd := workdir(t)
	tg := target("storefront-prod", "web") // the symptom's target; the drifted object can be another one
	files, sum, err := Apply(wd, tg, contract.FixSpec{Plugin: "gitops", Op: OpResync, Fields: fields("kind", "Deployment", "name", "api")})
	if err != nil {
		t.Fatal(err)
	}
	kust := filepath.Join(wd, "storefront/overlays/prod/kustomization.yaml")
	b, _ := os.ReadFile(kust)
	if len(files) != 1 || files[0] != "storefront/overlays/prod/kustomization.yaml" || !strings.Contains(string(b), "- patch: |-  # remedy: "+pid) ||
		!strings.Contains(string(b), `remedy.io/resync: "`+pid+`"`) || !strings.Contains(sum, "Deployment/api") {
		t.Fatalf("%v %s\n%s", files, sum, b)
	}
	out := build(t, filepath.Join(wd, "storefront/overlays/prod"))
	if !strings.Contains(out, "remedy.io/resync: "+pid) {
		t.Fatalf("annotation not rendered:\n%s", out)
	}
	if strings.Count(out, "remedy.io/resync") != 1 {
		t.Fatal("annotation on more than the one object")
	}
	// again (a later incident): the same entry gets the new id, no second entry
	_, _, err = Apply(wd, tg, contract.FixSpec{Plugin: "gitops", Op: OpResync, Fields: map[string]any{ProposalField: "config_drift/api/2", "kind": "Deployment", "name": "api"}})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(kust)
	if strings.Count(string(b), "remedy.io/resync") != 1 || !strings.Contains(string(b), `"config_drift/api/2"`) {
		t.Fatalf("second resync:\n%s", b)
	}
	// the proposal's target is the object it changes (propose.ChangedTarget): a Service of the environment
	svc := target("storefront-prod", "api")
	svc.Kind = "Service"
	if _, sum, err := Apply(wd, svc, contract.FixSpec{Plugin: "gitops", Op: OpResync, Fields: fields("kind", "Service", "name", "api")}); err != nil || !strings.Contains(sum, "Service/api") {
		t.Fatalf("resync with the changed object as target: %v %s", err, sum)
	}
	// an object the environment does not declare, bad names, Helm: refused
	for _, f := range []map[string]any{fields("kind", "Deployment", "name", "nope"), fields("kind", "deployment", "name", "api"), fields("kind", "Service", "name", "a b")} {
		if _, _, err := Apply(wd, tg, contract.FixSpec{Plugin: "gitops", Op: OpResync, Fields: f}); err == nil {
			t.Fatalf("accepted %v", f)
		}
	}
}
