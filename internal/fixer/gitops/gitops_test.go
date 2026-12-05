package gitops

import (
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
)

var update = flag.Bool("update", false, "rewrite golden files")

const pid = "resource_limit_misconfiguration/api/0a1b2c3d"

// workdir: a temp copy of testdata/repo.
func workdir(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir("testdata/repo", func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel("testdata/repo", p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

// snapshot: every file of a tree (relative path → content).
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(root, p)
			out[filepath.ToSlash(rel)] = string(b)
		}
		return nil
	})
	return out
}

// diff: a line diff (LCS); every line not reported is byte-identical. Returns the number of removed lines.
func diff(old, new string) (string, int) {
	var a []string
	if old != "" {
		a = strings.Split(old, "\n")
	}
	b := strings.Split(new, "\n")
	n, m := len(a), len(b)
	l := make([][]int, n+1)
	for i := range l {
		l[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				l[i][j] = l[i+1][j+1] + 1
			} else {
				l[i][j] = max(l[i+1][j], l[i][j+1])
			}
		}
	}
	var out strings.Builder
	removed := 0
	i, j, open := 0, 0, false
	for i < n || j < m {
		switch {
		case i < n && j < m && a[i] == b[j]:
			i, j, open = i+1, j+1, false
		case j < m && (i == n || l[i][j+1] > l[i+1][j]):
			if !open {
				out.WriteString("@@ line " + strconv.Itoa(j+1) + "\n")
				open = true
			}
			out.WriteString("+" + b[j] + "\n")
			j++
		default:
			if !open {
				out.WriteString("@@ line " + strconv.Itoa(j+1) + "\n")
				open = true
			}
			out.WriteString("-" + a[i] + "\n")
			removed++
			i++
		}
	}
	return out.String(), removed
}

// treeDiff: the diff of every changed file (sorted), and the number of removed / replaced lines.
func treeDiff(before, after map[string]string) (string, int, []string) {
	var files []string
	for f, s := range after {
		if before[f] != s {
			files = append(files, f)
		}
	}
	for f := range before {
		if _, ok := after[f]; !ok {
			files = append(files, f)
		}
	}
	sort.Strings(files)
	var b strings.Builder
	total := 0
	for _, f := range files {
		d, r := diff(before[f], after[f])
		total += r
		b.WriteString("=== " + f + "\n" + d)
	}
	return b.String(), total, files
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", "golden", name+".txt")
	if *update {
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run go test -update)", err)
	}
	if string(want) != got {
		t.Fatalf("%s: diff mismatch\n--- got\n%s--- want\n%s", name, got, want)
	}
}

// kustomizeBin: a kustomize command, or nil when none is installed.
func kustomizeBin() []string {
	if p, err := exec.LookPath("kustomize"); err == nil {
		return []string{p, "build"}
	}
	if p, err := exec.LookPath("kubectl"); err == nil {
		return []string{p, "kustomize"}
	}
	return nil
}

func build(t *testing.T, dir string) string {
	t.Helper()
	bin := kustomizeBin()
	if bin == nil {
		t.Log("no kustomize / kubectl: render check skipped")
		return ""
	}
	out, err := exec.Command(bin[0], append(bin[1:], dir)...).CombinedOutput()
	if err != nil {
		t.Fatalf("kustomize build %s: %v\n%s", dir, err, out)
	}
	return string(out)
}

func target(ns, name string) contract.Target {
	return contract.Target{Kind: "k8s-workload", Namespace: ns, Name: name, Repo: "/r"}
}

func fields(kv ...any) map[string]any {
	m := map[string]any{ProposalField: pid}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return m
}

func TestApply(t *testing.T) {
	cases := []struct {
		name       string
		target     contract.Target
		change     contract.FixSpec
		files      []string // expected files_changed
		maxRemoved int      // replaced lines allowed in existing files
		summary    []string // substrings of the summary
		render     string   // overlay to build (kustomize) …
		want       []string // … and what the build must contain
		notWant    []string // … and must not
	}{
		{
			name:   "kustomize-new-patch",
			target: target("storefront-prod", "api"),
			change: contract.FixSpec{Plugin: "gitops", Op: OpSetResources, Fields: fields("limits.memory", "128Mi", "requests.memory", "32Mi")},
			files:  []string{"storefront/overlays/prod/kustomization.yaml", "storefront/overlays/prod/patch-api.yaml"},
			summary: []string{"storefront 的 prod 环境", "Deployment/api 容器 api", "limits.memory 64Mi → 128Mi", "requests.memory 16Mi → 32Mi",
				"storefront/overlays/prod/patch-api.yaml"},
			render:  "storefront/overlays/prod",
			want:    []string{"memory: 128Mi", "image: ghcr.io/example/storefront-api:8583a3a"},
			notWant: nil,
		},
		{
			name:       "kustomize-existing-patch",
			target:     target("storefront-staging", "api"),
			change:     contract.FixSpec{Plugin: "gitops", Op: OpSetResources, Fields: fields("container", "api", "limits.memory", "128Mi", "limits.cpu", "500m")},
			files:      []string{"storefront/overlays/staging/patch-api.yaml"},
			maxRemoved: 1,
			summary:    []string{"limits.memory 96Mi → 128Mi", "limits.cpu → 500m(原来没有设置)"},
			render:     "storefront/overlays/staging",
			want:       []string{"memory: 128Mi", "cpu: 500m"},
		},
		{
			name:   "kustomize-probe",
			target: target("api-factory-dev", "api-factory"),
			change: contract.FixSpec{Plugin: "gitops", Op: OpSetProbe, Fields: fields("probe", "liveness", "period_seconds", 30.0, "failure_threshold", 5.0)},
			files:  []string{"api-factory/overlays/dev/kustomization.yaml", "api-factory/overlays/dev/patch-api-factory.yaml"},
			// the overlay's inline JSON patch on the same Deployment stays and still applies
			summary: []string{"api-factory 的 dev 环境", "livenessProbe", "periodSeconds 20 → 30", "failureThreshold 3 → 5"},
			render:  "api-factory/overlays/dev",
			want:    []string{"periodSeconds: 30", "failureThreshold: 5", "path: /livez", "value: demo"},
		},
		{
			name:       "kustomize-replicas-entry",
			target:     target("api-factory-prod", "api-factory"),
			change:     contract.FixSpec{Plugin: "gitops", Op: OpSetReplicas, Value: 3.0, Fields: fields()},
			files:      []string{"api-factory/overlays/prod/kustomization.yaml"},
			maxRemoved: 1,
			summary:    []string{"replicas 2 → 3"},
			render:     "api-factory/overlays/prod",
			want:       []string{"replicas: 3"},
		},
		{
			name:   "kustomize-replicas-patch",
			target: target("storefront-dev", "web"),
			change: contract.FixSpec{Plugin: "gitops", Op: OpSetReplicas, Value: 4.0, Fields: fields()},
			files:  []string{"storefront/overlays/dev/kustomization.yaml", "storefront/overlays/dev/patch-web.yaml"},
			render: "storefront/overlays/dev",
			want:   []string{"replicas: 4"},
		},
		{
			name:   "rollout-json-patch",
			target: target("sample-app-prod", "sample-app"),
			change: contract.FixSpec{Plugin: "gitops", Op: OpSetResources, Fields: fields("limits.memory", "128Mi", "limits.cpu", "1")},
			files:  []string{"sample-app/overlays/prod/kustomization.yaml", "sample-app/overlays/prod/patch-sample-app.yaml"},
			// a JSON patch keeps the Rollout's container intact (a strategic-merge patch would drop its image)
			summary: []string{"Rollout/sample-app 容器 app", "limits.memory 64Mi → 128Mi", "limits.cpu → 1"},
			render:  "sample-app/overlays/prod",
			want:    []string{"memory: 128Mi", "image: ghcr.io/example/sample-app:031766f", "readinessProbe"},
		},
		{
			name:       "rollout-replicas-entry",
			target:     target("sample-app-dev", "sample-app"),
			change:     contract.FixSpec{Plugin: "gitops", Op: OpSetReplicas, Value: 3.0, Fields: fields()},
			files:      []string{"sample-app/overlays/dev/kustomization.yaml"},
			maxRemoved: 1,
			summary:    []string{"replicas 2 → 3"},
			render:     "sample-app/overlays/dev",
			want:       []string{"replicas: 3"},
		},
		{
			name:       "helm-resources",
			target:     target("storefront-prod", "worker"),
			change:     contract.FixSpec{Plugin: "gitops", Op: OpSetResources, Fields: fields("limits.memory", "128Mi")},
			files:      []string{"storefront/worker/values-prod.yaml"},
			summary:    []string{"storefront 的 prod 环境", "Deployment/worker 容器 worker", "limits.memory 64Mi → 128Mi", "storefront/worker/values-prod.yaml"},
			maxRemoved: 0,
		},
		{
			name:    "helm-replicas",
			target:  target("storefront-staging", "worker"),
			change:  contract.FixSpec{Plugin: "gitops", Op: OpSetReplicas, Value: "3", Fields: fields()},
			files:   []string{"storefront/worker/values-staging.yaml"},
			summary: []string{"replicas 2 → 3"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wd := workdir(t)
			before := snapshot(t, wd)
			files, sum, err := Apply(wd, tc.target, tc.change)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(files, ",") != strings.Join(tc.files, ",") {
				t.Fatalf("files = %v, want %v", files, tc.files)
			}
			for _, s := range tc.summary {
				if !strings.Contains(sum, s) {
					t.Errorf("summary %q lacks %q", sum, s)
				}
			}
			after := snapshot(t, wd)
			d, removed, changed := treeDiff(before, after)
			if strings.Join(changed, ",") != strings.Join(tc.files, ",") {
				t.Fatalf("changed on disk %v, reported %v", changed, files)
			}
			if removed > tc.maxRemoved {
				t.Fatalf("%d lines removed/replaced, want <= %d:\n%s", removed, tc.maxRemoved, d)
			}
			if !strings.Contains(d, "remedy: "+pid) {
				t.Errorf("no remedy marker in the diff:\n%s", d)
			}
			golden(t, tc.name, d)
			for _, f := range changed { // nothing outside the environment's own files
				if strings.Contains(f, "/base/") || strings.HasSuffix(f, "chart/values.yaml") {
					t.Fatalf("edited a shared file %s", f)
				}
			}

			// idempotent: the same op again changes nothing and says so
			_, _, err = Apply(wd, tc.target, tc.change)
			if err == nil || !strings.Contains(err.Error(), "没有要改的") {
				t.Fatalf("second apply: %v", err)
			}
			if again := snapshot(t, wd); len(again) != len(after) {
				t.Fatal("second apply changed the tree")
			} else {
				for f, s := range after {
					if again[f] != s {
						t.Fatalf("second apply changed %s", f)
					}
				}
			}

			if tc.render != "" {
				out := build(t, filepath.Join(wd, tc.render))
				if out == "" {
					return
				}
				for _, s := range tc.want {
					if !strings.Contains(out, s) {
						t.Errorf("kustomize build lacks %q:\n%s", s, out)
					}
				}
				for _, s := range tc.notWant {
					if strings.Contains(out, s) {
						t.Errorf("kustomize build has %q", s)
					}
				}
			}
		})
	}
}

// TestOtherEnvironmentsUntouched: a prod fix leaves what dev and staging render unchanged.
func TestOtherEnvironmentsUntouched(t *testing.T) {
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl")
	}
	wd := workdir(t)
	devBefore := build(t, filepath.Join(wd, "storefront/overlays/dev"))
	stBefore := build(t, filepath.Join(wd, "storefront/overlays/staging"))
	if _, _, err := Apply(wd, target("storefront-prod", "api"), contract.FixSpec{Op: OpSetResources, Fields: fields("limits.memory", "128Mi")}); err != nil {
		t.Fatal(err)
	}
	if build(t, filepath.Join(wd, "storefront/overlays/dev")) != devBefore || build(t, filepath.Join(wd, "storefront/overlays/staging")) != stBefore {
		t.Fatal("a prod fix changed another environment")
	}
}

func TestHelmRender(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("no helm")
	}
	wd := workdir(t)
	if _, _, err := Apply(wd, target("storefront-prod", "worker"), contract.FixSpec{Op: OpSetResources, Fields: fields("limits.memory", "128Mi")}); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(helm, "template", "w", filepath.Join(wd, "storefront/worker/chart"), "-f", filepath.Join(wd, "storefront/worker/values-prod.yaml")).CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	// Helm merges the env's resources over the chart's: the limit changes, the requests stay
	if !strings.Contains(string(out), "memory: 128Mi") || !strings.Contains(string(out), "memory: 16Mi") {
		t.Fatalf("helm template:\n%s", out)
	}
}

func TestRefused(t *testing.T) {
	res := func(kv ...any) contract.FixSpec {
		return contract.FixSpec{Plugin: "gitops", Op: OpSetResources, Fields: fields(kv...)}
	}
	cases := []struct {
		name   string
		target contract.Target
		change contract.FixSpec
		kind   error  // errAmbiguous / errRefused
		msg    string // substring of the error
	}{
		{"ambiguous-namespace", target("team-a-dev", "x"), res("limits.memory", "128Mi"), errAmbiguous, "team(a-dev), team-a(dev)"},
		{"ambiguous-container", target("batch-prod", "batch"), res("limits.memory", "512Mi"), errAmbiguous, "batch, proxy"},
		{"unknown-container", target("batch-prod", "batch"), res("container", "nope", "limits.memory", "512Mi"), errRefused, "没有容器 nope"},
		{"base-only", target("notes-dev", "notes"), res("limits.memory", "128Mi"), errRefused, "不改 base"},
		{"unregistered-namespace", target("kube-system", "coredns"), res("limits.memory", "128Mi"), errRefused, "没有 app.yaml"},
		{"no-namespace", target("", "api"), res("limits.memory", "128Mi"), errRefused, "namespace"},
		{"unknown-workload", target("storefront-prod", "nope"), res("limits.memory", "128Mi"), errAmbiguous, "nope"},
		{"memory-milli", target("storefront-prod", "api"), res("limits.memory", "128m"), errRefused, "小写 m"},
		{"memory-bare-number", target("storefront-prod", "api"), res("limits.memory", 134217728.0), errRefused, "要带单位"},
		{"memory-too-big", target("storefront-prod", "api"), res("limits.memory", "512Gi"), errRefused, "超出范围"},
		{"memory-10x", target("storefront-prod", "api"), res("limits.memory", "1Gi"), errRefused, "超过 10 倍"},
		{"cpu-garbage", target("storefront-prod", "api"), res("limits.cpu", "two"), errRefused, "写法不对"},
		{"request-over-limit", target("storefront-prod", "api"), res("requests.memory", "128Mi"), errRefused, "大于 limits.memory"},
		{"request-over-limit-in-change", target("storefront-prod", "api"), res("requests.cpu", "2", "limits.cpu", "1"), errRefused, "大于 limits.cpu"},
		{"unknown-field", target("storefront-prod", "api"), res("limits.gpu", "1"), errRefused, "limits.gpu"},
		{"no-values", target("storefront-prod", "api"), res(), errRefused, "至少要有"},
		{"replicas-zero", target("storefront-prod", "api"), contract.FixSpec{Op: OpSetReplicas, Value: 0.0}, errRefused, "超出范围"},
		{"replicas-51", target("storefront-prod", "api"), contract.FixSpec{Op: OpSetReplicas, Value: 51.0}, errRefused, "超出范围"},
		{"replicas-fraction", target("storefront-prod", "api"), contract.FixSpec{Op: OpSetReplicas, Value: 2.5}, errRefused, "整数"},
		{"replicas-hpa", target("batch-prod", "batch"), contract.FixSpec{Op: OpSetReplicas, Value: 3.0}, errRefused, "HorizontalPodAutoscaler"},
		{"probe-kind", target("storefront-prod", "api"), contract.FixSpec{Op: OpSetProbe, Fields: fields("probe", "ready", "period_seconds", 10.0)}, errRefused, "liveness / readiness / startup"},
		{"probe-range", target("storefront-prod", "api"), contract.FixSpec{Op: OpSetProbe, Fields: fields("probe", "liveness", "period_seconds", 0.0)}, errRefused, "超出范围"},
		{"probe-timeout-range", target("storefront-prod", "api"), contract.FixSpec{Op: OpSetProbe, Fields: fields("probe", "liveness", "timeout_seconds", 600.0)}, errRefused, "超出范围"},
		{"probe-path", target("storefront-prod", "api"), contract.FixSpec{Op: OpSetProbe, Fields: fields("probe", "liveness", "path", "healthz; rm -rf")}, errRefused, "path"},
		{"probe-new-without-handler", target("storefront-prod", "api"), contract.FixSpec{Op: OpSetProbe, Fields: fields("probe", "startup", "period_seconds", 10.0)}, errRefused, "同时给 path 和 port"},
		{"probe-tcp-to-http", target("batch-prod", "batch"), contract.FixSpec{Op: OpSetProbe, Fields: fields("container", "batch", "probe", "liveness", "path", "/healthz")}, errRefused, "tcpSocket"},
		{"probe-unknown-port-name", target("storefront-prod", "api"), contract.FixSpec{Op: OpSetProbe, Fields: fields("probe", "liveness", "port", "admin")}, errRefused, "没有叫 admin 的端口"},
		{"helm-probe-not-exposed", target("storefront-prod", "worker"), contract.FixSpec{Op: OpSetProbe, Fields: fields("probe", "liveness", "period_seconds", 30.0)}, errRefused, "没有把 livenessProbe 放进 values"},
		{"wrong-plugin", target("storefront-prod", "api"), contract.FixSpec{Plugin: "api-factory", Op: OpSetResources, Fields: fields("limits.memory", "128Mi")}, errRefused, "api-factory"},
		{"unknown-op", target("storefront-prod", "api"), contract.FixSpec{Op: "set-image", Fields: fields()}, errRefused, "set-image"},
		{"value-with-resources", target("storefront-prod", "api"), contract.FixSpec{Op: OpSetResources, Value: "128Mi", Fields: fields("limits.memory", "128Mi")}, errRefused, "不接受 path / value"},
		{"file-mismatch", target("storefront-prod", "api"), contract.FixSpec{Op: OpSetResources, File: "storefront/base/api.yaml", Fields: fields("limits.memory", "128Mi")}, errRefused, "不是这个环境该改的文件"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wd := workdir(t)
			before := snapshot(t, wd)
			_, _, err := Apply(wd, tc.target, tc.change)
			if err == nil {
				t.Fatal("accepted")
			}
			if !errors.Is(err, tc.kind) || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("err = %v, want %v containing %q", err, tc.kind, tc.msg)
			}
			if _, _, changed := treeDiff(before, snapshot(t, wd)); len(changed) > 0 {
				t.Fatalf("refused but changed %v", changed)
			}
		})
	}
}

// TestContainerChoice: with two containers, naming one works and only that one changes.
func TestContainerChoice(t *testing.T) {
	wd := workdir(t)
	_, sum, err := Apply(wd, target("batch-prod", "batch"), contract.FixSpec{Op: OpSetResources, Fields: fields("container", "proxy", "limits.memory", "64Mi")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sum, "容器 proxy") || !strings.Contains(sum, "原来没有设置") {
		t.Fatal(sum)
	}
	b, _ := os.ReadFile(filepath.Join(wd, "batch/overlays/prod/patch-batch.yaml"))
	if !strings.Contains(string(b), "- name: proxy") || strings.Contains(string(b), "- name: batch") {
		t.Fatalf("patch:\n%s", b)
	}
}

// TestSequentialOps: two different ops on one workload share the one patch file.
func TestSequentialOps(t *testing.T) {
	wd := workdir(t)
	tg := target("storefront-prod", "api")
	if _, _, err := Apply(wd, tg, contract.FixSpec{Op: OpSetResources, Fields: fields("limits.memory", "128Mi")}); err != nil {
		t.Fatal(err)
	}
	files, _, err := Apply(wd, tg, contract.FixSpec{Op: OpSetProbe, Fields: fields("probe", "readiness", "timeout_seconds", 3.0)})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0] != "storefront/overlays/prod/patch-api.yaml" {
		t.Fatalf("files = %v", files)
	}
	files, sum, err := Apply(wd, tg, contract.FixSpec{Op: OpSetResources, Fields: fields("limits.memory", "192Mi")})
	if err != nil || len(files) != 1 || !strings.Contains(sum, "128Mi → 192Mi") {
		t.Fatalf("%v %s %v", files, sum, err)
	}
	b, _ := os.ReadFile(filepath.Join(wd, "storefront/overlays/prod/patch-api.yaml"))
	if strings.Count(string(b), "- name: api") != 1 || strings.Count(string(b), "memory:") != 1 {
		t.Fatalf("patch:\n%s", b)
	}
	if out := build(t, filepath.Join(wd, "storefront/overlays/prod")); out != "" && (!strings.Contains(out, "memory: 192Mi") || !strings.Contains(out, "timeoutSeconds: 3")) {
		t.Fatalf("render:\n%s", out)
	}
}

func TestHandle(t *testing.T) {
	r := Handle(contract.PluginRequest{Schema: contract.SchemaPlugin, Op: "capabilities"})
	if !r.OK || strings.Join(r.Ops, ",") != "set-resources,set-probe,set-replicas,rollback,scale-out,revert,resync,restore-probe,restore-config,restore-scheduling" {
		t.Fatalf("%+v", r)
	}
	if r := Handle(contract.PluginRequest{Schema: "plugin/v0", Op: "capabilities"}); r.OK {
		t.Fatal("wrong schema accepted")
	}
	if r := Handle(contract.PluginRequest{Schema: contract.SchemaPlugin, Op: "apply"}); r.OK {
		t.Fatal("apply without change accepted")
	}
	wd := workdir(t)
	tg := target("storefront-prod", "api")
	r = Handle(contract.PluginRequest{Schema: contract.SchemaPlugin, Op: "apply", Workdir: wd, Target: &tg,
		Change: &contract.FixSpec{Plugin: "gitops", Op: OpSetReplicas, Value: 3.0}})
	if !r.OK || len(r.FilesChanged) != 2 || r.Summary == "" {
		t.Fatalf("%+v", r)
	}
	b, _ := os.ReadFile(filepath.Join(wd, "storefront/overlays/prod/patch-api.yaml"))
	if !strings.Contains(string(b), "replicas: 3  # remedy\n") { // no proposal id: the bare marker
		t.Fatalf("patch:\n%s", b)
	}
}

// TestOpsMatchAIVocabulary: the AI may only propose ops this plugin lands, and vice versa.
func TestOpsMatchAIVocabulary(t *testing.T) {
	var vocab []string
	for op := range ai.FixOps["gitops"] {
		vocab = append(vocab, op)
	}
	sort.Strings(vocab)
	var ops []string
	for _, op := range Ops() {
		if !slices.Contains(PlatformOps(), op) {
			ops = append(ops, op)
		}
	}
	sort.Strings(ops)
	if strings.Join(vocab, ",") != strings.Join(ops, ",") {
		t.Fatalf("ai.FixOps[gitops] = %v, plugin ops = %v", vocab, ops)
	}
	// every field the vocabulary allows passes the plugin's field check
	for _, c := range []contract.FixSpec{
		{Op: OpSetResources, Fields: map[string]any{"container": "api", "limits.cpu": "1", "limits.memory": "1Gi", "requests.cpu": "500m", "requests.memory": "512Mi"}},
		{Op: OpSetProbe, Fields: map[string]any{"container": "api", "probe": "liveness", "path": "/healthz", "port": 8080.0, "initial_delay_seconds": 5.0, "period_seconds": 10.0, "timeout_seconds": 2.0, "failure_threshold": 3.0}},
	} {
		if _, err := parse(c); err != nil {
			t.Errorf("%s: %v", c.Op, err)
		}
	}
}
