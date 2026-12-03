package workloadspec

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
