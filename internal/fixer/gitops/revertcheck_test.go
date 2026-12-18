package gitops

import (
	"os/exec"
	"strings"
	"testing"
)

func deploy(replicas any, container map[string]any) map[string]any {
	return map[string]any{"kind": "Deployment", "metadata": map[string]any{"name": "api"},
		"spec": map[string]any{"replicas": replicas, "template": map[string]any{"spec": map[string]any{
			"containers": []any{container}}}}}
}

// Field by field: a field the commit added is gone when live lacks it or carries another value (an API default); a
// field it changed must show the old value (live may add defaults); the repository must hold the old value.
func TestRevertRemaining(t *testing.T) {
	plain := map[string]any{"name": "api", "image": "api:1"}
	always := map[string]any{"name": "api", "image": "api:1", "imagePullPolicy": "Always"}
	c := CommitChange{Before: deploy(2, plain), After: deploy(3, always), Now: deploy(2, plain)}
	c.Paths = FieldPaths(c.Before, c.After)
	if strings.Join(c.Paths, ",") != "containers[api].imagePullPolicy,replicas" {
		t.Fatalf("paths %v", c.Paths)
	}
	liveOK := deploy(2.0, map[string]any{"name": "api", "image": "api:1", "imagePullPolicy": "IfNotPresent", "terminationMessagePath": "/dev/termination-log"})
	if r := RevertRemaining(c, liveOK); len(r) != 0 {
		t.Errorf("gone, with defaults: %v", r)
	}
	if r := RevertRemaining(c, deploy(2, always)); len(r) != 1 || !strings.Contains(r[0], "imagePullPolicy: live object still has the value the commit set") {
		t.Errorf("still Always: %v", r)
	}
	if r := RevertRemaining(c, deploy(3, plain)); len(r) != 1 || !strings.Contains(r[0], "replicas: live value differs") {
		t.Errorf("replicas still 3: %v", r)
	}
	notReverted := c
	notReverted.Now = c.After
	if r := RevertRemaining(notReverted, liveOK); len(r) != 2 || !strings.Contains(r[0], "repository does not hold") {
		t.Errorf("repository not reverted: %v", r)
	}
	others := c
	others.Others = []string{"ConfigMap/api-config"}
	if r := RevertRemaining(others, liveOK); len(r) != 1 {
		t.Errorf("other objects: %v", r)
	}
	if r := RevertRemaining(c, nil); len(r) != 1 {
		t.Errorf("no live object: %v", r)
	}
	gated := c
	gated.After = deploy(2, plain)
	gated.After["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["schedulingGates"] = []any{map[string]any{"name": "x/hold"}}
	gated.Paths = FieldPaths(gated.Before, gated.After)
	if r := RevertRemaining(gated, deploy(2, plain)); len(r) != 0 || strings.Join(gated.Paths, ",") != "schedulingGates" {
		t.Errorf("gate removed: %v %v", r, gated.Paths)
	}
	stillGated := deploy(2, plain)
	stillGated["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["schedulingGates"] = []any{map[string]any{"name": "x/hold"}}
	if r := RevertRemaining(gated, stillGated); len(r) != 1 {
		t.Errorf("gate still live: %v", r)
	}
}

// RenderCommit over a real history: the culprit, then its revert merged.
func TestRenderCommitAfterRevert(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl")
	}
	base := "storefront/base/api.yaml"
	wd := gitRepo(t, [3]string{base, apiEnvGood, "env: [{ name: FAULTS_DIR, value: /etc/faults }, { name: TX_TIMEOUT, value: \"1s\" }]"})
	out, err := exec.Command("git", "-C", wd, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	culprit := strings.TrimSpace(string(out))[:12]
	if _, _, err := Apply(wd, target("storefront-prod", "api"), revertChangeSpec(ProposalField, "p1")); err != nil {
		t.Fatal(err)
	}
	before, err := RenderCommit(wd, "storefront-prod", "api", culprit)
	if err != nil {
		t.Fatal(err)
	}
	// the working copy holds the revert (not committed: render("") reads the working tree)
	if strings.Join(before.Paths, ",") != "containers[api].env[TX_TIMEOUT]" || len(before.Others) != 0 {
		t.Fatalf("%v %v", before.Paths, before.Others)
	}
	if r := RevertRemaining(before, before.Before); len(r) != 0 {
		t.Errorf("live as before the commit: %v", r)
	}
	if r := RevertRemaining(before, before.After); len(r) != 1 {
		t.Errorf("live as at the commit: %v", r)
	}
	if _, err := RenderCommit(wd, "storefront-prod", "api", "not-a-hash"); err == nil {
		t.Error("bad hash accepted")
	}
}
