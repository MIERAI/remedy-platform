package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/propose"
	"github.com/MIERAI/remedy-platform/internal/store"
)

func TestRun(t *testing.T) {
	var out bytes.Buffer
	if code := run(strings.NewReader(`{"schema":"plugin/v1","op":"capabilities"}`), &out); code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	var resp contract.PluginResponse
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || !resp.OK || strings.Join(resp.Ops, ",") != "set-resources,set-probe,set-replicas,rollback,scale-out,revert,resync,restore-probe,restore-config,restore-scheduling" {
		t.Fatalf("%+v %v", resp, err)
	}
	out.Reset()
	if code := run(strings.NewReader(`not json`), &out); code == 0 {
		t.Fatal("invalid request must exit non-zero")
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.OK || resp.Schema != contract.SchemaPlugin {
		t.Fatalf("%+v %v", resp, err)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return string(out)
}

// TestEndToEnd: an AI-style L1 diagnosis → Proposer → the built plugin over plugin/v1 (internal/fixer)
// → a localgit PR. The PR branch renders (kustomize build) with the new limit in prod only.
func TestEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the plugin")
	}
	t.Setenv("TMPDIR", t.TempDir())
	ctx := context.Background()
	bin := t.TempDir()
	if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "remedy-fixer-gitops"), ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	repo, _ := filepath.EvalSymlinks(t.TempDir())
	if out, err := exec.Command("cp", "-R", "../../internal/fixer/gitops/testdata/repo/.", repo).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "init")

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	fg := localgit.New()
	// AI diagnoses carry no verify: the per-category default (user config verify.defaults) supplies it;
	// without one the proposer would not open a PR at all.
	p := &propose.Proposer{Store: st, Forge: fg, Fixer: fixer.New(bin), VerifyDefaults: map[string]contract.VerifySpec{
		"resource_limit_misconfiguration": {Source: "prometheus", Expect: "== 0", Within: "7d", Hold: "24h",
			Query: `sum(increase(kube_pod_container_status_restarts_total{namespace="$namespace",pod=~"$name-.*"}[1h])) or vector(0)`}}}

	s := contract.Symptom{Schema: contract.SchemaSymptom, ID: "sym-1", Kind: "availability-burn", Source: "alertmanager",
		Target:   contract.Target{Kind: "k8s-workload", Name: "api", Namespace: "storefront-prod", Repo: repo},
		StartsAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), Summary: "api 反复 OOMKilled"}
	d := contract.Diagnosis{Schema: contract.SchemaDiagnosis, ID: "d-1", Symptom: "sym-1", By: "ai", Model: "m",
		Conclusion: &contract.Conclusion{Cause: "内存上限太小", Category: "resource_limit_misconfiguration", Layer: contract.L1Config, Confidence: 0.9},
		Fix:        &contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "128Mi"}},
		At:         time.Now()}
	r, err := p.Handle(ctx, propose.Input{Incident: "inc-1", Symptom: s, Diagnosis: d})
	if err != nil || r.Action != propose.ActionOpen {
		t.Fatalf("%+v %v", r, err)
	}
	m, err := fg.Show(ctx, repo, r.PR.ID)
	if err != nil {
		t.Fatal(err)
	}
	if m.Title != "[remedy] storefront-prod/api: 调整容器的资源(limits.memory 128Mi)" ||
		!strings.Contains(m.Body, "> storefront 的 prod 环境: Deployment/api 容器 api: limits.memory 64Mi → 128Mi") ||
		!strings.Contains(m.Body, `{namespace="storefront-prod",pod=~"api-.*"}`) {
		t.Fatalf("title %q body:\n%s", m.Title, m.Body)
	}
	changed := strings.Fields(git(t, repo, "diff", "--name-only", "main", r.PR.Branch))
	if strings.Join(changed, ",") != "storefront/overlays/prod/kustomization.yaml,storefront/overlays/prod/patch-api.yaml" {
		t.Fatalf("branch changes %v", changed)
	}
	patch := git(t, repo, "show", r.PR.Branch+":storefront/overlays/prod/patch-api.yaml")
	if !strings.Contains(patch, "memory: 128Mi  # remedy: "+r.Proposal.ID) {
		t.Fatalf("patch:\n%s", patch)
	}

	// render the PR branch
	var kbin []string
	if k, err := exec.LookPath("kustomize"); err == nil {
		kbin = []string{k, "build"}
	} else if k, err := exec.LookPath("kubectl"); err == nil {
		kbin = []string{k, "kustomize"}
	} else {
		t.Skip("no kustomize / kubectl: render check skipped")
	}
	co := filepath.Join(t.TempDir(), "co")
	git(t, repo, "worktree", "add", "-q", co, r.PR.Branch)
	defer git(t, repo, "worktree", "remove", "--force", co)
	build := func(dir string) string {
		out, err := exec.Command(kbin[0], append(kbin[1:], filepath.Join(co, dir))...).CombinedOutput()
		if err != nil {
			t.Fatalf("kustomize build %s: %v %s", dir, err, out)
		}
		return string(out)
	}
	prod, dev := build("storefront/overlays/prod"), build("storefront/overlays/dev")
	api := func(rendered string) string { // the api Deployment's document
		for _, doc := range strings.Split(rendered, "\n---\n") {
			if strings.Contains(doc, "kind: Deployment") && strings.Contains(doc, "\n  name: api\n") {
				return doc
			}
		}
		t.Fatalf("no api Deployment in:\n%s", rendered)
		return ""
	}
	if a := api(prod); !strings.Contains(a, "memory: 128Mi") || !strings.Contains(a, "image: ghcr.io/example/storefront-api:") {
		t.Fatalf("prod api:\n%s", a)
	}
	if a := api(dev); strings.Contains(a, "128Mi") || !strings.Contains(a, "memory: 64Mi") {
		t.Fatalf("dev changed:\n%s", a)
	}
	if _, err := os.Stat(filepath.Join(repo, "storefront/overlays/prod/patch-api.yaml")); err == nil {
		t.Fatal("main checkout changed")
	}
}

// TestEndToEndRollback: a deploy-induced fault's mitigation (rollback) → Proposer (mitigation track) →
// the built plugin → a localgit PR. "Previous" comes from the repository history of the overlay; the
// platform's record (from / to) agrees with it.
func TestEndToEndRollback(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the plugin")
	}
	t.Setenv("TMPDIR", t.TempDir())
	ctx := context.Background()
	bin := t.TempDir()
	if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "remedy-fixer-gitops"), ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	repo, _ := filepath.EvalSymlinks(t.TempDir())
	if out, err := exec.Command("cp", "-R", "../../internal/fixer/gitops/testdata/repo/.", repo).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	kust := filepath.Join(repo, "storefront/overlays/prod/kustomization.yaml")
	orig, _ := os.ReadFile(kust)
	api := "- name: ghcr.io/example/storefront-api\n    newTag: \"8583a3a\""
	git(t, repo, "init", "-q", "-b", "main")
	os.WriteFile(kust, []byte(strings.Replace(string(orig), api, strings.Replace(api, "8583a3a", "1111111", 1), 1)), 0o644)
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "prod: api 1111111")
	os.WriteFile(kust, orig, 0o644)
	git(t, repo, "commit", "-qam", "promote api 8583a3a to prod")

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	fg := localgit.New()
	p := &propose.Proposer{Store: st, Forge: fg, Fixer: fixer.New(bin)}
	s := contract.Symptom{Schema: contract.SchemaSymptom, ID: "sym-2", Kind: "availability-burn", Source: "alertmanager",
		Target:   contract.Target{Kind: "k8s-workload", Name: "api", Namespace: "storefront-prod", Repo: repo},
		StartsAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), Summary: "api 5xx 增加"}
	d := contract.Diagnosis{Schema: contract.SchemaDiagnosis, ID: "d-2", Symptom: "sym-2", By: "rule", Rule: "deploy-regression-rollback",
		Conclusion: &contract.Conclusion{Cause: "新版本引入了问题", Category: "bad_deployment", Layer: contract.L3Code},
		Mitigation: &contract.Mitigation{
			Fix:    contract.FixSpec{Plugin: "gitops", Op: "rollback", Fields: map[string]any{"container": "api", "from": "8583a3a", "to": "1111111"}},
			Verify: &contract.VerifySpec{Source: "prometheus", Query: `max(ALERTS{alertname="ErrorBudgetBurn",slo="api"}) or vector(0)`, Expect: "== 0", Within: "2h", Hold: "15m"},
			Why:    "症状在上线 8583a3a 之后 4 分钟开始"},
		At: time.Now()}
	r, err := p.Handle(ctx, propose.Input{Incident: "inc-2", Symptom: s, Diagnosis: d, Track: contract.TrackMitigation})
	if err != nil || r.Action != propose.ActionOpen {
		t.Fatalf("%+v %v", r, err)
	}
	m, err := fg.Show(ctx, repo, r.PR.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(m.Title, "[remedy] 止血 storefront-prod/api: 回滚容器 api 的镜像(8583a3a → 1111111)") ||
		!strings.Contains(m.Body, "回滚 8583a3a → 1111111(1111111 是") || !strings.Contains(m.Body, "git 历史") ||
		!strings.Contains(m.Body, "这是止血, 不是根因修法") || !strings.Contains(m.Body, "症状在上线 8583a3a 之后 4 分钟开始") {
		t.Fatalf("title %q body:\n%s", m.Title, m.Body)
	}
	if !strings.HasPrefix(r.PR.Branch, "remedy/mitigation-rollback-api-") || !r.Proposal.Verify.Mitigation {
		t.Fatalf("%+v", r.Proposal)
	}
	kb := git(t, repo, "show", r.PR.Branch+":storefront/overlays/prod/kustomization.yaml")
	if !strings.Contains(kb, `newTag: "1111111"  # remedy: `+r.Proposal.ID) || !strings.Contains(kb, "- name: ghcr.io/example/storefront-web\n    newTag: \"8583a3a\"") {
		t.Fatalf("kustomization:\n%s", kb)
	}
}
