package gitops

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func haveRenderer() bool {
	_, e1 := exec.LookPath("kustomize")
	_, e2 := exec.LookPath("kubectl")
	return e1 == nil || e2 == nil
}

func TestRenderSpecText(t *testing.T) {
	wd := workdir(t)
	r, err := Render(wd, "storefront-dev", "api")
	if err != nil {
		t.Fatal(err)
	}
	txt := r.SpecText()
	for _, want := range []string{"Deployment api", "container api", "livenessProbe", "readinessProbe", "resources"} {
		if !strings.Contains(txt, want) {
			t.Errorf("spec text lacks %q:\n%s", want, txt)
		}
	}
	if haveRenderer() && !r.Rendered {
		t.Errorf("a renderer is on PATH but the base was used: %s", r.Source)
	}
}

func TestSpecTextHidesSecrets(t *testing.T) {
	r := &Rendered{Kind: "Deployment", Name: "w", Source: "t", Object: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
		"containers": []any{map[string]any{"name": "w", "env": []any{
			map[string]any{"name": "API_TOKEN", "value": "s3cr3t"},
			map[string]any{"name": "DATABASE_URL", "value": "postgres://app:hunter2@db:5432/app?sslmode=sometimes"},
			map[string]any{"name": "PW", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "pg", "key": "uri"}}},
		}}},
	}}}}}
	txt := r.SpecText()
	for _, bad := range []string{"s3cr3t", "hunter2"} {
		if strings.Contains(txt, bad) {
			t.Fatalf("secret %q shown:\n%s", bad, txt)
		}
	}
	for _, want := range []string{"sslmode=sometimes", "secretKeyRef", "app:***@db"} {
		if !strings.Contains(txt, want) {
			t.Errorf("lacks %q:\n%s", want, txt)
		}
	}
}

// TestValidateRefusesBrokenRender: a fix whose environment no longer builds is refused (the dry-run).
func TestValidateRefusesBrokenRender(t *testing.T) {
	if !haveRenderer() {
		t.Skip("no kustomize / kubectl")
	}
	wd := workdir(t)
	k := filepath.Join(wd, "storefront", "overlays", "dev", "kustomization.yaml")
	b, err := os.ReadFile(k)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(k, append(b, []byte("\nresources: [does-not-exist.yaml]\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = Apply(wd, contract.Target{Kind: "k8s-workload", Namespace: "storefront-dev", Name: "api"},
		contract.FixSpec{Plugin: "gitops", Op: OpSetReplicas, Value: 3.0})
	if err == nil || !strings.Contains(err.Error(), "拒绝") {
		t.Fatalf("broken overlay accepted: %v", err)
	}
}

// TestSpecTextPodFields: scheduling / DNS / volume / init fields of the pod template are shown when set.
func TestSpecTextPodFields(t *testing.T) {
	r := &Rendered{Kind: "Deployment", Name: "w", Source: "t", Object: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
		"nodeSelector": map[string]any{"disk": "ssd"},
		"dnsPolicy":    "None", "dnsConfig": map[string]any{"nameservers": []any{"10.0.0.53"}},
		"volumes": []any{map[string]any{"name": "data", "persistentVolumeClaim": map[string]any{"claimName": "pg-data"}},
			map[string]any{"name": "creds", "secret": map[string]any{"secretName": "pg"}}},
		"initContainers": []any{map[string]any{"name": "wait", "image": "busybox", "command": []any{"sh", "-c", "until nc -z db 5432; do sleep 1; done"}}},
		"containers":     []any{map[string]any{"name": "w"}},
	}}}}}
	txt := r.SpecText()
	for _, want := range []string{"nodeSelector: {disk: ssd}", "dnsPolicy: None", "dnsConfig: {nameservers: [10.0.0.53]}",
		"volumes: data (persistentVolumeClaim pg-data); creds (secret pg)", "initContainer wait: image busybox, command [sh, -c, until nc -z db 5432; do sleep 1; done]"} {
		if !strings.Contains(txt, want) {
			t.Errorf("lacks %q:\n%s", want, txt)
		}
	}
	plain := (&Rendered{Kind: "Deployment", Name: "w", Source: "t", Object: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
		"containers": []any{map[string]any{"name": "w"}}}}}}}).SpecText()
	for _, no := range []string{"nodeSelector", "volumes", "initContainer", "dns"} {
		if strings.Contains(plain, no) {
			t.Errorf("unset %s shown:\n%s", no, plain)
		}
	}
}
