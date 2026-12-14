package gitops

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// runtimeSurface: the fix surface of a runtime-configuration fault (axisrules.FixSurface(RuntimeConfig), spelled out so
// the test reads on its own).
const runtimeSurface = "env,envFrom,args,command,volumeMounts,volumes,ports"

const (
	apiBase     = "storefront/base/api.yaml"
	apiMetaGood = "metadata: { name: api }"
	apiMetaTeam = "metadata: { name: api, annotations: { team: storefront-ops } }"
	apiEnvBad   = "env: [{ name: FAULTS_DIR, value: /etc/faults }, { name: TX_TIMEOUT, value: \"s3cr3t-1s\" }]"
)

func partialSpec(surface string) contract.FixSpec {
	if surface == "" {
		return revertChangeSpec(ProposalField, "p1")
	}
	return revertChangeSpec(ProposalField, "p1", SurfaceField, surface)
}

func needKustomize(t *testing.T) {
	t.Helper()
	if kustomizeBin() == nil {
		t.Skip("no kustomize / kubectl: revert-change renders the history")
	}
}

func readFile(t *testing.T, wd, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(wd, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// 1: a commit that only changes what the fault's fix surface covers: partial and whole revert give the same tree,
// the same files and the same summary.
func TestPartialRevertSameAsWholeWhenOnlySurface(t *testing.T) {
	needKustomize(t)
	// one repository, copied: the two runs see the same commits (two repositories built a second apart would have
	// different commit hashes, and the summaries name the commit)
	whole := gitRepo(t, [3]string{apiBase, apiEnvGood, apiEnvBad})
	part := copyRepo(t, whole)
	fw, sw, err := Apply(whole, target("storefront-prod", "api"), partialSpec(""))
	if err != nil {
		t.Fatal(err)
	}
	fp, sp, err := Apply(part, target("storefront-prod", "api"), partialSpec(runtimeSurface))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(fw, ",") != strings.Join(fp, ",") || sw != sp {
		t.Fatalf("differs:\n%v %s\n%v %s", fw, sw, fp, sp)
	}
	if readFile(t, whole, apiBase) != readFile(t, part, apiBase) {
		t.Fatal("trees differ")
	}
}

// copyRepo: a copy of a working copy, .git included (same commits, same hashes).
func copyRepo(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	if out, err := exec.Command("cp", "-R", src+"/.", dst).CombinedOutput(); err != nil {
		t.Fatalf("copy: %v %s", err, out)
	}
	return dst
}

// 2: a commit that also carries an unrelated metadata annotation: only the env change is undone, the annotation
// stays, and the summary names the fields (never a value).
func TestPartialRevertKeepsBundledChange(t *testing.T) {
	needKustomize(t)
	wd := gitRepo(t)
	commitEdits(t, wd, "tune api", [3]string{apiBase, apiEnvGood, apiEnvBad}, [3]string{apiBase, apiMetaGood, apiMetaTeam})
	files, sum, err := Apply(wd, target("storefront-prod", "api"), partialSpec(runtimeSurface))
	if err != nil {
		t.Fatal(err)
	}
	got := readFile(t, wd, apiBase)
	if strings.Contains(got, "TX_TIMEOUT") || !strings.Contains(got, apiEnvGood) {
		t.Fatalf("env change not undone:\n%s", got)
	}
	if !strings.Contains(got, apiMetaTeam) {
		t.Fatalf("unrelated annotation not kept: %s\n%s", sum, got)
	}
	if strings.Join(files, ",") != apiBase {
		t.Fatalf("files %v", files)
	}
	for _, want := range []string{"containers[api].env[TX_TIMEOUT]", "metadata.annotations"} {
		if !strings.Contains(sum, want) {
			t.Errorf("summary lacks %q: %s", want, sum)
		}
	}
	if !strings.HasPrefix(sum, i18n.T("gx.revert-change.partial", "", "", "", "", "", "")[:strings.Index(i18n.T("gx.revert-change.partial"), "%")]) {
		t.Errorf("not the partial summary: %s", sum)
	}
	// 5: field names only; no value reaches the summary
	for _, v := range []string{"s3cr3t-1s", "storefront-ops"} {
		if strings.Contains(sum, v) {
			t.Errorf("summary leaks a value %q: %s", v, sum)
		}
	}
}

// 3: the kept change is a field a fault can come from (a volume mount): the guard reverts the whole commit and the
// summary says why.
func TestPartialRevertFallsBackWhenInseparable(t *testing.T) {
	needKustomize(t)
	wd := gitRepo(t)
	const mounts = "volumeMounts: [{ name: faults, mountPath: /etc/faults, readOnly: true }]"
	commitEdits(t, wd, "tune api", [3]string{apiBase, apiEnvGood, apiEnvBad}, [3]string{apiBase, mounts, strings.Replace(mounts, "readOnly: true", "readOnly: false", 1)})
	// the surface holds env only: the adjacent volumeMounts line is outside, in the same hunk
	_, sum, err := Apply(wd, target("storefront-prod", "api"), partialSpec("env"))
	if err != nil {
		t.Fatal(err)
	}
	got := readFile(t, wd, apiBase)
	if strings.Contains(got, "TX_TIMEOUT") || strings.Contains(got, "readOnly: false") {
		t.Fatalf("not the whole revert:\n%s", got)
	}
	if !strings.Contains(sum, i18n.T("gx.revert-change.whole.guard", "containers[api].volumeMounts[faults]")) {
		t.Errorf("no fallback reason: %s", sum)
	}
}

// 3c: an unrelated change no fault can come from (a Deployment annotation) in the same hunk as the fault's change
// (the replicas two lines below): cannot be separated, the whole commit is reverted and the summary says why.
func TestPartialRevertFallsBackWhenOneHunkMixes(t *testing.T) {
	needKustomize(t)
	wd := gitRepo(t)
	const replicas = "replicas: 2 "
	commitEdits(t, wd, "tune api", [3]string{apiBase, apiMetaGood, apiMetaTeam}, [3]string{apiBase, replicas, "replicas: 0 "})
	_, sum, err := Apply(wd, target("storefront-prod", "api"), partialSpec("replicas,resources"))
	if err != nil {
		t.Fatal(err)
	}
	got := readFile(t, wd, apiBase)
	if strings.Contains(got, "replicas: 0") || strings.Contains(got, "team:") {
		t.Fatalf("not the whole revert:\n%s", got)
	}
	if !strings.Contains(sum, i18n.T("gx.partial.why.mixed")) {
		t.Errorf("no fallback reason: %s", sum)
	}
}

// 3b: the commit adds a file: no partial revert, whole revert.
func TestPartialRevertFallsBackOnAddedFile(t *testing.T) {
	needKustomize(t)
	wd := gitRepo(t)
	commitEdits(t, wd, "tune api", [3]string{apiBase, apiEnvGood, apiEnvBad}, [3]string{apiBase, apiMetaGood, apiMetaTeam})
	extra := filepath.Join(wd, "storefront", "base", "notes.txt")
	if err := os.WriteFile(extra, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, a := range [][]string{{"add", "-A"}, {"commit", "-q", "--amend", "--no-edit"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-C", wd}, a...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	_, sum, err := Apply(wd, target("storefront-prod", "api"), partialSpec(runtimeSurface))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readFile(t, wd, apiBase), "team: storefront-ops") {
		t.Fatal("expected the whole revert")
	}
	if !strings.Contains(sum, i18n.T("gx.partial.why.unsupported")) {
		t.Errorf("no fallback reason: %s", sum)
	}
}

// 4: switch off (no surface sent): the whole commit, bundled change included, and the old summary text.
func TestPartialRevertOffIsTheOldWholeRevert(t *testing.T) {
	needKustomize(t)
	wd := gitRepo(t)
	commitEdits(t, wd, "tune api", [3]string{apiBase, apiEnvGood, apiEnvBad}, [3]string{apiBase, apiMetaGood, apiMetaTeam})
	files, sum, err := Apply(wd, target("storefront-prod", "api"), partialSpec(""))
	if err != nil {
		t.Fatal(err)
	}
	got := readFile(t, wd, apiBase)
	if strings.Contains(got, "TX_TIMEOUT") || strings.Contains(got, "team:") {
		t.Fatalf("whole commit not reverted:\n%s", got)
	}
	if !strings.Contains(sum, "release") && !strings.Contains(sum, "tune api") {
		t.Errorf("summary: %s", sum)
	}
	if strings.Contains(sum, i18n.T("gx.revert-change.whole", "", "")[:8]) || strings.Contains(sum, "部分") {
		t.Errorf("partial text without the switch: %s", sum)
	}
	if len(files) != 1 {
		t.Fatalf("files %v", files)
	}
}

// captureLog: the plugin's log lines written while f runs (not parallel: logOut is package state).
func captureLog(t *testing.T, f func()) string {
	t.Helper()
	var b strings.Builder
	old := logOut
	logOut = &b
	defer func() { logOut = old }()
	f()
	return b.String()
}

// 6: the guard's fallback is logged (reason key and field paths, never a value) and explained in the summary.
func TestPartialRevertGuardLogsAndExplains(t *testing.T) {
	needKustomize(t)
	wd := gitRepo(t)
	const res = "limits: { memory: 64Mi }"
	// the commit brings the fault in the env and raises the memory limit; the diagnosis names resources (wrong)
	commitEdits(t, wd, "tune api", [3]string{apiBase, apiEnvGood, apiEnvBad}, [3]string{apiBase, res, "limits: { memory: 128Mi }"})
	var sum string
	log := captureLog(t, func() {
		var err error
		_, sum, err = Apply(wd, target("storefront-prod", "api"), partialSpec("resources"))
		if err != nil {
			t.Fatal(err)
		}
	})
	if got := readFile(t, wd, apiBase); strings.Contains(got, "TX_TIMEOUT") || strings.Contains(got, "128Mi") {
		t.Fatalf("not the whole revert:\n%s", got)
	}
	if !strings.Contains(log, "reason=gx.partial.why.guard") || !strings.Contains(log, "containers[api].env[TX_TIMEOUT]") {
		t.Fatalf("log: %q", log)
	}
	want := i18n.T("gx.revert-change.whole.guard", "containers[api].env[TX_TIMEOUT]")
	if !strings.Contains(sum, want) {
		t.Fatalf("summary lacks the guard's reason:\n%s", sum)
	}
	for _, v := range []string{"s3cr3t-1s", "128Mi", "64Mi"} {
		if strings.Contains(sum, v) || strings.Contains(log, v) {
			t.Errorf("a value %q leaks: %s | %s", v, sum, log)
		}
	}
}

// 7: switch off (no surface sent): exactly the old whole revert — the same staged tree as `git revert --no-commit`,
// the old summary text byte for byte, and no log line.
func TestPartialRevertOffIsByteIdentical(t *testing.T) {
	needKustomize(t)
	wd := gitRepo(t)
	commitEdits(t, wd, "tune api", [3]string{apiBase, apiEnvGood, apiEnvBad}, [3]string{apiBase, apiMetaGood, apiMetaTeam})
	ref := copyRepo(t, wd)
	var files []string
	var sum string
	log := captureLog(t, func() {
		var err error
		files, sum, err = Apply(wd, target("storefront-prod", "api"), partialSpec(""))
		if err != nil {
			t.Fatal(err)
		}
	})
	if log != "" {
		t.Fatalf("log with the switch off: %q", log)
	}
	git := func(dir string, args ...string) string {
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(ref, "revert", "--no-commit", "--no-edit", "HEAD")
	if a, b := git(wd, "diff", "--cached", "HEAD"), git(ref, "diff", "--cached", "HEAD"); a != b {
		t.Fatalf("staged change differs from git revert:\n%s\n---\n%s", a, b)
	}
	head := git(wd, "rev-parse", "HEAD")
	note, err := Validate(wd, mustResolve(t, wd))
	if err != nil {
		t.Fatal(err)
	}
	want := i18n.T("gx.revert-change", head[:12], "tune api", "api", strings.Join(files, ", ")) + note
	if sum != want {
		t.Fatalf("summary:\n%q\nwant\n%q", sum, want)
	}
}

func mustResolve(t *testing.T, wd string) *location {
	t.Helper()
	loc, err := resolve(wd, "storefront-prod", "api")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}
