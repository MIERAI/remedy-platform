package gitops

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// gitRepo: a temp copy of testdata/repo as a git repository whose history has, for each edit, one
// commit (the first commit is the fixture as is).
func gitRepo(t *testing.T, edits ...[3]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	wd := workdir(t)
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
	for i, e := range edits { // {file, old, new}
		p := filepath.Join(wd, e[0])
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), e[1]) {
			t.Fatalf("%s lacks %q", e[0], e[1])
		}
		if err := os.WriteFile(p, []byte(strings.Replace(string(b), e[1], e[2], 1)), 0o644); err != nil {
			t.Fatal(err)
		}
		run("commit", "-q", "-am", "release "+string(rune('a'+i)))
	}
	return wd
}

const prodKust = "storefront/overlays/prod/kustomization.yaml"

func rollback(kv ...any) contract.FixSpec {
	return contract.FixSpec{Plugin: "gitops", Op: OpRollback, Fields: fields(kv...)}
}

func TestRollbackKustomizeFromHistory(t *testing.T) {
	// history: api at 1111111 (web untouched), then the release of api: 1111111 → 8583a3a
	wd := gitRepo(t,
		[3]string{prodKust, "- name: ghcr.io/example/storefront-api\n    newTag: \"8583a3a\"", "- name: ghcr.io/example/storefront-api\n    newTag: \"1111111\""},
		[3]string{prodKust, "- name: ghcr.io/example/storefront-api\n    newTag: \"1111111\"", "- name: ghcr.io/example/storefront-api\n    newTag: \"8583a3a\""},
	)
	before := snapshot(t, wd)
	files, sum, err := Apply(wd, target("storefront-prod", "api"), rollback("from", "8583a3a", "to", "1111111", TrackField, "mitigation"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(files, ",") != prodKust {
		t.Fatalf("files %v", files)
	}
	for _, s := range []string{"storefront 的 prod 环境", "Deployment/api 容器 api", "ghcr.io/example/storefront-api 回滚 8583a3a → 1111111",
		"git 历史", "和平台的上线记录一致", "只改这个环境"} {
		if !strings.Contains(sum, s) {
			t.Errorf("summary %q lacks %q", sum, s)
		}
	}
	d, removed, changed := treeDiff(before, snapshot(t, wd))
	if len(changed) != 1 || removed != 1 {
		t.Fatalf("diff:\n%s", d)
	}
	// only the api entry changed; the web image keeps 8583a3a; the marker is on the line
	if !strings.Contains(d, `+    newTag: "1111111"  # remedy: `+pid) || strings.Contains(d, "storefront-web") {
		t.Fatalf("diff:\n%s", d)
	}
	if out := build(t, filepath.Join(wd, "storefront/overlays/prod")); out != "" {
		if !strings.Contains(out, "image: ghcr.io/example/storefront-api:1111111") || !strings.Contains(out, "image: ghcr.io/example/storefront-web:8583a3a") {
			t.Fatalf("render:\n%s", out)
		}
	}
	// without the platform's record, history alone decides
	wd2 := gitRepo(t,
		[3]string{prodKust, "- name: ghcr.io/example/storefront-api\n    newTag: \"8583a3a\"", "- name: ghcr.io/example/storefront-api\n    newTag: \"1111111\""},
		[3]string{prodKust, "- name: ghcr.io/example/storefront-api\n    newTag: \"1111111\"", "- name: ghcr.io/example/storefront-api\n    newTag: \"8583a3a\""},
	)
	if _, sum, err := Apply(wd2, target("storefront-prod", "api"), rollback()); err != nil || !strings.Contains(sum, "8583a3a → 1111111") || strings.Contains(sum, "上线记录一致") {
		t.Fatalf("%s %v", sum, err)
	}
}

func TestRollbackHelmFromHistory(t *testing.T) {
	vals := "storefront/worker/values-prod.yaml"
	wd := gitRepo(t,
		[3]string{vals, `tag: "c02473d"`, `tag: "b9e57e4"`},
		[3]string{vals, `tag: "b9e57e4"`, `tag: "c02473d"`},
	)
	files, sum, err := Apply(wd, target("storefront-prod", "worker"), rollback("to", "b9e57e4"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(files, ",") != vals || !strings.Contains(sum, "ghcr.io/example/storefront-worker 回滚 c02473d → b9e57e4") {
		t.Fatalf("%v %s", files, sum)
	}
	b, _ := os.ReadFile(filepath.Join(wd, vals))
	if !strings.Contains(string(b), `tag: "b9e57e4"  # remedy: `+pid) || !strings.Contains(string(b), "# prod: image.tag is set by promotions") {
		t.Fatalf("values:\n%s", b)
	}
	if helm, err := exec.LookPath("helm"); err == nil {
		out, err := exec.Command(helm, "template", "w", filepath.Join(wd, "storefront/worker/chart"), "-f", filepath.Join(wd, vals), "--set", "database.secret=x").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "storefront-worker:b9e57e4") {
			t.Fatalf("helm template: %v\n%s", err, out)
		}
	}
}

// TestRollbackPlatformRecordOnly: no git history (e.g. a shallow clone): the platform's record decides,
// and the summary says where the version came from.
func TestRollbackPlatformRecordOnly(t *testing.T) {
	wd := workdir(t) // not a git repository
	_, sum, err := Apply(wd, target("storefront-prod", "api"), rollback("from", "8583a3a", "to", "1111111"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sum, "8583a3a → 1111111") || !strings.Contains(sum, "取自平台的上线记录") || !strings.Contains(sum, "不是 git 仓库") {
		t.Fatal(sum)
	}
}

func TestRollbackRefused(t *testing.T) {
	hist := func(t *testing.T) string {
		return gitRepo(t,
			[3]string{prodKust, "- name: ghcr.io/example/storefront-api\n    newTag: \"8583a3a\"", "- name: ghcr.io/example/storefront-api\n    newTag: \"1111111\""},
			[3]string{prodKust, "- name: ghcr.io/example/storefront-api\n    newTag: \"1111111\"", "- name: ghcr.io/example/storefront-api\n    newTag: \"8583a3a\""},
		)
	}
	cases := []struct {
		name   string
		wd     func(t *testing.T) string
		target contract.Target
		change contract.FixSpec
		msg    string
	}{
		{"history-disagrees", hist, target("storefront-prod", "api"), rollback("to", "2222222"), "对不上"},
		{"already-changed", hist, target("storefront-prod", "api"), rollback("from", "3333333", "to", "1111111"), "已经有人改过"},
		{"no-history-no-record", workdir, target("storefront-prod", "api"), rollback(), "判断不了上一个版本"},
		{"never-changed", func(t *testing.T) string { return gitRepo(t) }, target("storefront-prod", "api"), rollback(), "一直是 8583a3a"},
		{"no-images-entry", workdir, target("notes-dev", "notes"), rollback("to", "1111111"), "不改 base"},
		{"bad-tag", workdir, target("storefront-prod", "api"), rollback("to", "x;rm -rf"), "不是合法的镜像 tag"},
		{"same-version", workdir, target("storefront-prod", "api"), rollback("from", "8583a3a", "to", "8583a3a"), "同一个版本"},
		{"value-given", workdir, target("storefront-prod", "api"), contract.FixSpec{Op: OpRollback, Value: "1111111"}, "不接受 path / value"},
		{"multi-container", workdir, target("batch-prod", "batch"), rollback("to", "1111111"), "多个容器"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wd := tc.wd(t)
			before := snapshot(t, wd)
			_, _, err := Apply(wd, tc.target, tc.change)
			if err == nil || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("err = %v, want %q", err, tc.msg)
			}
			if !errors.Is(err, errRefused) && !errors.Is(err, errAmbiguous) {
				t.Fatalf("not a refusal: %v", err)
			}
			after := snapshot(t, wd)
			for f, s := range before {
				if after[f] != s {
					t.Fatalf("refused but changed %s", f)
				}
			}
		})
	}
}

func TestScaleOut(t *testing.T) {
	scale := func(by any) contract.FixSpec {
		return contract.FixSpec{Plugin: "gitops", Op: OpScaleOut, Fields: fields("by", by, TrackField, "mitigation")}
	}
	cases := []struct {
		name   string
		target contract.Target
		by     any
		file   string
		want   string
	}{
		{"base-replicas", target("storefront-prod", "api"), 2.0, "storefront/overlays/prod/patch-api.yaml", "replicas(扩容 +2) 2 → 4"},
		{"overlay-entry", target("api-factory-prod", "api-factory"), 1.0, "api-factory/overlays/prod/kustomization.yaml", "replicas(扩容 +1) 2 → 3"},
		{"helm", target("storefront-prod", "worker"), 3.0, "storefront/worker/values-prod.yaml", "replicas(扩容 +3) 2 → 5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wd := workdir(t)
			files, sum, err := Apply(wd, tc.target, scale(tc.by))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(strings.Join(files, ","), tc.file) || !strings.Contains(sum, tc.want) {
				t.Fatalf("%v %s", files, sum)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		target contract.Target
		by     any
		msg    string
	}{
		{"hpa", target("batch-prod", "batch"), 1.0, "HorizontalPodAutoscaler"},
		{"too-many", target("storefront-prod", "api"), 11.0, "超出范围"},
		{"zero", target("storefront-prod", "api"), 0.0, "超出范围"},
		{"fraction", target("storefront-prod", "api"), 1.5, "整数"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := Apply(workdir(t), tc.target, scale(tc.by)); err == nil || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("err = %v, want %q", err, tc.msg)
			}
		})
	}
}

// TestMitigationMemoryOnlyUp: a mitigation's set-resources may only raise the memory limit.
func TestMitigationMemoryOnlyUp(t *testing.T) {
	ch := func(mem string) contract.FixSpec {
		return contract.FixSpec{Plugin: "gitops", Op: OpSetResources, Fields: fields("limits.memory", mem, TrackField, "mitigation")}
	}
	if _, _, err := Apply(workdir(t), target("storefront-prod", "api"), ch("32Mi")); err == nil || !strings.Contains(err.Error(), "只能调大") {
		t.Fatalf("decrease accepted: %v", err)
	}
	if _, sum, err := Apply(workdir(t), target("storefront-prod", "api"), ch("128Mi")); err != nil || !strings.Contains(sum, "64Mi → 128Mi") {
		t.Fatalf("%s %v", sum, err)
	}
	// the same decrease as a root fix is allowed (a limit that is simply too large)
	if _, _, err := Apply(workdir(t), target("storefront-prod", "api"), contract.FixSpec{Op: OpSetResources, Fields: fields("limits.memory", "48Mi")}); err != nil {
		t.Fatal(err)
	}
}

// TestRollbackToEarlierHealthy: two releases in a row (8583a3a → 2222222 → 1111111); the platform's record says the
// last healthy version is 8583a3a (2222222 never ran healthy): accepted, because the repository history shows this
// environment ran 8583a3a. A version the history never had is still refused.
func TestRollbackToEarlierHealthy(t *testing.T) {
	repo := func(t *testing.T) string {
		return gitRepo(t,
			[3]string{prodKust, "- name: ghcr.io/example/storefront-api\n    newTag: \"8583a3a\"", "- name: ghcr.io/example/storefront-api\n    newTag: \"2222222\""},
			[3]string{prodKust, "- name: ghcr.io/example/storefront-api\n    newTag: \"2222222\"", "- name: ghcr.io/example/storefront-api\n    newTag: \"1111111\""},
		)
	}
	_, sum, err := Apply(repo(t), target("storefront-prod", "api"), rollback("from", "1111111", "to", "8583a3a"))
	if err != nil || !strings.Contains(sum, "1111111 → 8583a3a") || !strings.Contains(sum, "持续健康") {
		t.Fatalf("%v %s", err, sum)
	}
	if _, _, err := Apply(repo(t), target("storefront-prod", "api"), rollback("from", "1111111", "to", "9999999")); err == nil || !strings.Contains(err.Error(), "对不上") {
		t.Fatalf("unknown version: %v", err)
	}
}

// A bad release that changed the whole image reference (repository AND tag) is rolled back to the whole previous
// reference — restoring only the tag kept the wrong repository (found via the ITBench benchmark, scenario s20).
func TestRollbackRestoresRepositoryToo(t *testing.T) {
	api := "- name: ghcr.io/example/storefront-api\n    newTag: \"8583a3a\""
	good := "- name: ghcr.io/example/storefront-api\n    newName: ghcr.io/example/storefront-api-v2\n    newTag: \"1111111\""
	bad := "- name: ghcr.io/example/storefront-api\n    newName: registry.example.net/other/api\n    newTag: \"2222222\""
	wd := gitRepo(t, [3]string{prodKust, api, good}, [3]string{prodKust, good, bad})
	files, sum, err := Apply(wd, target("storefront-prod", "api"), rollback("from", "2222222", "to", "1111111", TrackField, "mitigation"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(wd, prodKust))
	if strings.Join(files, ",") != prodKust || !strings.Contains(string(b), "newName: ghcr.io/example/storefront-api-v2  # remedy: "+pid) ||
		!strings.Contains(string(b), `newTag: "1111111"  # remedy: `+pid) || strings.Contains(string(b), "registry.example.net") {
		t.Fatalf("%v %s\n%s", files, sum, b)
	}
	if !strings.Contains(sum, "registry.example.net/other/api:2222222") || !strings.Contains(sum, "ghcr.io/example/storefront-api-v2:1111111") {
		t.Errorf("summary %q", sum)
	}
	if out := build(t, filepath.Join(wd, "storefront/overlays/prod")); out != "" && !strings.Contains(out, "image: ghcr.io/example/storefront-api-v2:1111111") {
		t.Fatalf("render:\n%s", out)
	}

	// the bad release added a newName the good one did not have: back to the base repository
	bad2 := "- name: ghcr.io/example/storefront-api\n    newName: registry.example.net/other/api\n    newTag: \"3333333\""
	wd = gitRepo(t, [3]string{prodKust, api, bad2})
	if _, _, err := Apply(wd, target("storefront-prod", "api"), rollback("from", "3333333", "to", "8583a3a")); err != nil {
		t.Fatal(err)
	}
	if out := build(t, filepath.Join(wd, "storefront/overlays/prod")); out != "" && !strings.Contains(out, "image: ghcr.io/example/storefront-api:8583a3a") {
		t.Fatalf("render:\n%s", out)
	}
}
