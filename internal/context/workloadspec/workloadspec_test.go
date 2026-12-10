package workloadspec

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/gitops"
)

type copyForge struct{ src string }

func (f copyForge) Checkout(_ context.Context, _ string) (string, error) {
	dst, err := os.MkdirTemp("", "ws-")
	if err != nil {
		return "", err
	}
	return dst, exec.Command("cp", "-R", f.src+"/.", dst).Run()
}

func TestEnrich(t *testing.T) {
	src, _ := filepath.Abs("../../fixer/gitops/testdata/repo")
	p := New(copyForge{src})
	s := contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "storefront-dev", Name: "api", Repo: "/r"}}
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if txt := s.Annotations[AnnotationSpec]; !strings.Contains(txt, "livenessProbe") || !strings.Contains(txt, "Desired state") {
		t.Fatalf("annotation: %q", txt)
	}
	s = contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "nowhere-dev", Name: "api", Repo: "/r"}}
	if err := p.Enrich(context.Background(), &s); err != nil || !strings.Contains(s.Annotations[AnnotationSpec], "no renderable workload") {
		t.Fatalf("unknown target: %v %q", err, s.Annotations[AnnotationSpec])
	}
	s = contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "storefront-dev", Name: "api"}}
	if err := p.Enrich(context.Background(), &s); err != nil || s.Annotations != nil {
		t.Fatal("no repo: left alone")
	}
}

func TestProbeFacts(t *testing.T) {
	obj := func(live, ready string) map[string]any {
		c := map[string]any{"name": "api", "livenessProbe": map[string]any{"httpGet": map[string]any{"path": live, "port": "http"}, "periodSeconds": 5, "failureThreshold": 2}}
		if ready != "" {
			c["readinessProbe"] = map[string]any{"httpGet": map[string]any{"path": ready, "port": "http"}}
		}
		return map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{c}}}}}
	}
	f := ProbeFacts(gitops.Workload{Kind: "Deployment", Name: "api", Object: obj("/health", "/healthz")})
	if f[LabelProbePathDiffers] != "1" || f[LabelProbeReadinessPath] != "/healthz" || f[LabelProbeContainer] != "api" ||
		f[LabelProbeFixPeriod] != "10" || f[LabelProbeFixThreshold] != "3" {
		t.Fatalf("differs: %v", f)
	}
	if f := ProbeFacts(gitops.Workload{Kind: "Deployment", Name: "api", Object: obj("/healthz", "/healthz")}); f[LabelProbePathDiffers] != "0" {
		t.Fatalf("same: %v", f)
	}
	if f := ProbeFacts(gitops.Workload{Kind: "Deployment", Name: "api", Object: obj("/healthz", "")}); f[LabelProbePathDiffers] != "0" {
		t.Fatalf("no readiness: %v", f)
	}
}

// RepoFacts: the newest commit at or before the symptom start that changed the workload's render; a later commit
// (after the symptom) does not count, an untouched workload gets "none", a directory without history no labels.
func TestRepoFacts(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	if _, err := exec.LookPath("kustomize"); err != nil {
		if _, err := exec.LookPath("kubectl"); err != nil {
			t.Skip("no kustomize / kubectl")
		}
	}
	src, _ := filepath.Abs("../../fixer/gitops/testdata/repo")
	dir := t.TempDir()
	if err := exec.Command("cp", "-R", src+"/.", dir).Run(); err != nil {
		t.Fatal(err)
	}
	if f := RepoFacts(dir, "storefront-dev", "api", time.Now()); f != nil {
		t.Fatalf("no history: %v", f)
	}
	start := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	git := func(at time.Time, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-C", dir}, args...)...)
		d := at.Format(time.RFC3339)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_AUTHOR_DATE="+d, "GIT_COMMITTER_DATE="+d)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	edit := func(old, new string) {
		p := filepath.Join(dir, "storefront/base/api.yaml")
		b, _ := os.ReadFile(p)
		if !strings.Contains(string(b), old) {
			t.Fatalf("api.yaml lacks %q", old)
		}
		os.WriteFile(p, []byte(strings.Replace(string(b), old, new, 1)), 0o644)
	}
	git(start.Add(-48*time.Hour), "init", "-q", "-b", "main")
	git(start.Add(-48*time.Hour), "add", "-A")
	git(start.Add(-48*time.Hour), "commit", "-q", "-m", "baseline")
	edit("value: /etc/faults", "value: /etc/faults-v2")
	git(start.Add(-10*time.Minute), "commit", "-q", "-am", "api: new faults dir")
	edit("value: /etc/faults-v2", "value: /etc/faults-v3")
	git(start.Add(10*time.Minute), "commit", "-q", "-am", "api: after the symptom")
	f := RepoFacts(dir, "storefront-dev", "api", start)
	if len(f[contract.LabelRepoCommit]) != 12 || f[contract.LabelRepoCommitLead] != "600" || f[contract.LabelRepoCommitSubject] != "api: new faults dir" ||
		f[contract.LabelRepoCommitFiles] != "storefront/base/api.yaml" {
		t.Fatalf("api: %v", f)
	}
	if f[contract.LabelRepoCommitPaths] != "containers[api].env[FAULTS_DIR]" {
		t.Fatalf("paths: %v", f)
	}
	if f := RepoFacts(dir, "storefront-dev", "web", start); f[contract.LabelRepoCommit] != "none" {
		t.Fatalf("web: %v", f)
	}
}

func TestTruncatePaths(t *testing.T) {
	if got := truncatePaths([]string{"a", "bb", "ccc"}, 100); got != "a,bb,ccc" {
		t.Error(got)
	}
	if got := truncatePaths([]string{"aaaa", "bbbb", "cccc"}, 10); got != "aaaa,bbbb,…" {
		t.Error(got)
	}
}
