package gitops

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// commitEdits applies {file, old, new} edits (old "" = append new) and commits them as one commit.
func commitEdits(t *testing.T, wd, msg string, edits ...[3]string) {
	t.Helper()
	for _, e := range edits {
		p := filepath.Join(wd, e[0])
		b, _ := os.ReadFile(p)
		s := string(b)
		if e[1] == "" {
			s += e[2]
		} else {
			if !strings.Contains(s, e[1]) {
				t.Fatalf("%s lacks %q", e[0], e[1])
			}
			s = strings.Replace(s, e[1], e[2], 1)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitCommit(t, wd, msg)
}

const apiFile = "storefront/base/api.yaml"

// A commit that changes api and the ConfigMap api references (volume storefront-faults) is undone as a whole; one
// that also changes an unreferenced ConfigMap, or any Secret (even one api references), is left to a human.
// A commit that changed the workload together with a network policy object (NetworkPolicy, Service, Ingress) is never
// undone by revert-change: the allow-list's network rule (revert only) relies on it to keep those objects a human's.
func TestRevertChangeRefusesNetworkObject(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl: revert-change renders the history")
	}
	tgt := target("storefront-prod", "api")
	for _, obj := range []string{
		"---\napiVersion: networking.k8s.io/v1\nkind: NetworkPolicy\nmetadata: { name: allow-api }\nspec: { podSelector: {}, policyTypes: [Ingress] }\n",
		"---\napiVersion: v1\nkind: Service\nmetadata: { name: api-extra }\nspec: { ports: [{ port: 80 }] }\n",
		"---\napiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata: { name: api }\nspec: { defaultBackend: { service: { name: api, port: { number: 80 } } } }\n",
	} {
		kind := strings.TrimPrefix(strings.Split(obj, "\n")[2], "kind: ")
		wd := gitRepo(t)
		commitEdits(t, wd, "api + "+kind, [3]string{apiFile, apiEnvGood, "env: [{ name: FAULTS_DIR, value: /tmp }]"}, [3]string{apiFile, "", obj})
		if _, _, err := Apply(wd, tgt, revertChangeSpec()); err == nil || !strings.Contains(err.Error(), kind) {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

func TestRevertChangeWithReferencedConfigMap(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl: revert-change renders the history")
	}
	tgt := target("storefront-prod", "api")
	cm := func(name, v string) string {
		return "---\napiVersion: v1\nkind: ConfigMap\nmetadata: { name: " + name + " }\ndata: { mode: \"" + v + "\" }\n"
	}
	// baseline has the referenced ConfigMap; the commit changes its value and api's env together
	wd := gitRepo(t)
	commitEdits(t, wd, "faults config", [3]string{apiFile, "", cm("storefront-faults", "off")})
	commitEdits(t, wd, "api: faults on", [3]string{apiFile, apiEnvGood, "env: [{ name: FAULTS_DIR, value: /etc/faults-v2 }]"},
		[3]string{apiFile, `mode: "off"`, `mode: "on"`})
	files, sum, err := Apply(wd, tgt, revertChangeSpec())
	if err != nil || strings.Join(files, ",") != apiFile || !strings.Contains(sum, "api: faults on") {
		t.Fatalf("referenced ConfigMap: %v %s %v", files, sum, err)
	}
	b, _ := os.ReadFile(filepath.Join(wd, apiFile))
	if !strings.Contains(string(b), apiEnvGood) || !strings.Contains(string(b), `mode: "off"`) {
		t.Fatalf("not reverted:\n%s", b)
	}
	// an unreferenced ConfigMap in the same commit
	wd = gitRepo(t)
	commitEdits(t, wd, "api + other config", [3]string{apiFile, apiEnvGood, "env: [{ name: FAULTS_DIR, value: /tmp }]"},
		[3]string{apiFile, "", cm("unrelated-settings", "x")})
	if _, _, err := Apply(wd, tgt, revertChangeSpec()); err == nil || !strings.Contains(err.Error(), "ConfigMap/unrelated-settings") {
		t.Errorf("unreferenced ConfigMap: %v", err)
	}
	// a Secret the workload references (imagePullSecrets ghcr-pull) in the same commit
	wd = gitRepo(t)
	commitEdits(t, wd, "api + pull secret", [3]string{apiFile, apiEnvGood, "env: [{ name: FAULTS_DIR, value: /tmp }]"},
		[3]string{apiFile, "", "---\napiVersion: v1\nkind: Secret\nmetadata: { name: ghcr-pull }\nstringData: { token: x }\n"})
	if _, _, err := Apply(wd, tgt, revertChangeSpec()); err == nil || !strings.Contains(err.Error(), "Secret") {
		t.Errorf("Secret: %v", err)
	}
	// the referenced ConfigMap plus another workload: still refused
	wd = gitRepo(t)
	commitEdits(t, wd, "faults config", [3]string{apiFile, "", cm("storefront-faults", "off")})
	commitEdits(t, wd, "api + web", [3]string{apiFile, `mode: "off"`, `mode: "on"`},
		[3]string{apiFile, apiEnvGood, "env: [{ name: FAULTS_DIR, value: /tmp }]"},
		[3]string{"storefront/base/web.yaml", "replicas: 2", "replicas: 3"})
	if _, _, err := Apply(wd, tgt, revertChangeSpec()); err == nil || !strings.Contains(err.Error(), "web") {
		t.Errorf("ConfigMap + web: %v", err)
	}
}

// RecentChange: the newest commit at or before a time that changed how the workload renders.
func TestRecentChange(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl")
	}
	wd := gitRepo(t, [3]string{apiFile, apiEnvGood, "env: [{ name: FAULTS_DIR, value: /tmp }]"}, // release a: api
		[3]string{"storefront/app.yaml", "", "# unrelated note\n"}) // release b: renders api the same
	rc, ok, err := RecentChange(wd, "storefront-prod", "api", time.Now().Add(time.Hour))
	if err != nil || !ok || rc.Subject != "release a" || len(rc.Files) != 1 || rc.Files[0] != apiFile || rc.At.IsZero() {
		t.Fatalf("%+v %v %v", rc, ok, err)
	}
	if strings.Join(rc.Paths, ",") != "containers[api].env[FAULTS_DIR]" || len(rc.Others) != 0 {
		t.Errorf("paths %v others %v", rc.Paths, rc.Others)
	}
	// web never changed
	if _, ok, err := RecentChange(wd, "storefront-prod", "web", time.Now().Add(time.Hour)); ok || err != nil {
		t.Errorf("web: %v %v", ok, err)
	}
	// commits after the time do not count
	if _, ok, err := RecentChange(wd, "storefront-prod", "api", time.Now().Add(-time.Hour)); ok || err != nil {
		t.Errorf("before every commit: %v %v", ok, err)
	}
}

// RecentChange says what else the commit changed: another workload blocks a clean revert, a ConfigMap the workload
// references does not.
func TestRecentChangeOthers(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl")
	}
	wd := gitRepo(t,
		[3]string{apiFile, apiEnvGood, "env: [{ name: FAULTS_DIR, value: /tmp }]"},
		[3]string{"storefront/base/web.yaml", "replicas: 2", "replicas: 3"})
	rc, ok, err := RecentChange(wd, "storefront-prod", "web", time.Now().Add(time.Hour))
	if err != nil || !ok || len(rc.Others) != 0 || strings.Join(rc.Paths, ",") != "replicas" {
		t.Fatalf("web alone: %+v %v %v", rc, ok, err)
	}
	wd = gitRepo(t, [3]string{apiFile, apiEnvGood, "env: [{ name: FAULTS_DIR, value: /tmp }]"})
	edit := func(file, old, new string) {
		p := filepath.Join(wd, file)
		b, _ := os.ReadFile(p)
		os.WriteFile(p, []byte(strings.Replace(string(b), old, new, 1)), 0o644)
	}
	edit("storefront/base/api.yaml", "/tmp", "/var")
	edit("storefront/base/web.yaml", "replicas: 2", "replicas: 4")
	gitCommit(t, wd, "two workloads")
	rc, ok, err = RecentChange(wd, "storefront-prod", "api", time.Now().Add(time.Hour))
	if err != nil || !ok || len(rc.Others) != 1 || rc.Others[0] != "Deployment/web" {
		t.Fatalf("api + web: %+v %v %v", rc, ok, err)
	}
}

// An upstream workload's commit (action_policy.revert_upstream): the proposal's target is the upstream workload
// (propose.ChangedTarget) and the fields name it; the commit is found in that workload's history (a later commit to
// another workload is skipped) and undone. Fields that do not name the target this call was handed are refused.
func TestRevertChangeUpstreamWorkload(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl: revert-change renders the history")
	}
	webFile := "storefront/base/web.yaml"
	webGood := `{ name: API_URL, value: "http://api:8080" }`
	wd := gitRepo(t,
		[3]string{webFile, webGood, `{ name: API_URL, value: "http://api:9999" }`},
		[3]string{apiFile, apiEnvGood, "env: [{ name: FAULTS_DIR, value: /etc/faults }, { name: TX_TIMEOUT, value: \"1s\" }]"},
	)
	web := target("storefront-prod", "web")
	for _, c := range []struct {
		name string
		tgt  contract.Target
		spec contract.FixSpec
	}{
		{"kind without name", web, revertChangeSpec("kind", "Deployment")},
		{"name without kind", web, revertChangeSpec("name", "web")},
		{"not a workload kind", web, revertChangeSpec("kind", "Service", "name", "web")},
		{"another workload than the target", target("storefront-prod", "api"), revertChangeSpec("kind", "Deployment", "name", "web")},
		{"the rendered kind differs", web, revertChangeSpec("kind", "StatefulSet", "name", "web")},
	} {
		if _, _, err := Apply(wd, c.tgt, c.spec); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
	files, sum, err := Apply(wd, web, revertChangeSpec("kind", "Deployment", "name", "web"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(files, ",") != webFile || !strings.Contains(sum, "release a") {
		t.Fatalf("%v %s", files, sum)
	}
	b, _ := os.ReadFile(filepath.Join(wd, webFile))
	if !strings.Contains(string(b), webGood) {
		t.Fatalf("web not reverted:\n%s", b)
	}
	if a, _ := os.ReadFile(filepath.Join(wd, apiFile)); !strings.Contains(string(a), "TX_TIMEOUT") {
		t.Fatalf("api touched:\n%s", a)
	}
}
