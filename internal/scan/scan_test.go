package scan

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// the zoo's gitops repo (e2e/zoo/gitops): web / api / worker / postgres / report, one environment (zoo)
func zooRepo(t *testing.T, edits map[string][][2]string) string {
	t.Helper()
	if _, err := exec.LookPath("kustomize"); err != nil {
		if _, err := exec.LookPath("kubectl"); err != nil {
			t.Skip("no kustomize / kubectl on PATH")
		}
	}
	src := filepath.Join("..", "..", "e2e", "zoo", "gitops")
	dst := t.TempDir()
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		s := strings.ReplaceAll(string(b), "@TAG@", "abc1234")
		for _, e := range edits[filepath.ToSlash(rel)] {
			if strings.Count(s, e[0]) != 1 {
				t.Fatalf("%s: %q occurs %d times", rel, e[0], strings.Count(s, e[0]))
			}
			s = strings.Replace(s, e[0], e[1], 1)
		}
		if err := os.MkdirAll(filepath.Join(dst, filepath.Dir(rel)), 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), []byte(s), 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

type copyForge struct{ src string }

func (c copyForge) Checkout(_ context.Context, repo string) (string, error) {
	dst, err := os.MkdirTemp("", "scan-test-")
	if err != nil {
		return "", err
	}
	return dst, exec.Command("cp", "-R", c.src+"/.", dst).Run()
}

// fakeProm: the first rule whose substrings all occur in the query answers.
type fakeProm struct {
	rules [][2]any // {[]string substrings, float64}
	seen  []string
}

func (f *fakeProm) Name() string { return "prometheus" }
func (f *fakeProm) Query(_ context.Context, q port.Query) (port.Result, error) {
	f.seen = append(f.seen, q.Expr)
	for _, r := range f.rules {
		ok := true
		for _, s := range r[0].([]string) {
			ok = ok && strings.Contains(q.Expr, s)
		}
		if ok {
			v := r[1].(float64)
			return port.Result{Value: &v, Series: 1}, nil
		}
	}
	z := 0.0
	return port.Result{Value: &z, Series: 1}, nil
}

const probeLine = "livenessProbe: { httpGet: { path: /healthz, port: http }, periodSeconds: 20, timeoutSeconds: 5, failureThreshold: 6 }"

func trigger(op string, fields map[string]any, name string) Trigger {
	cat := map[string]string{"set-probe": "probe_misconfiguration", "set-resources": "resource_limit_misconfiguration", "set-replicas": "traffic_spike"}[op]
	return Trigger{Incident: "inc-1", Category: cat, Change: contract.FixSpec{Plugin: "gitops", Op: op, Fields: fields},
		Target: contract.Target{Kind: "k8s-workload", Namespace: "storefront-zoo", Name: name, Repo: "/repo"}, At: time.Now()}
}

func TestProbeTwinFoundHealthyNot(t *testing.T) {
	// api was fixed (its probe is back to /healthz); worker has the same wrong liveness path
	repo := zooRepo(t, map[string][][2]string{
		"storefront/base/worker.yaml": {{probeLine, "livenessProbe: { httpGet: { path: /health, port: http }, periodSeconds: 5, timeoutSeconds: 1, failureThreshold: 2 }"}},
	})
	prom := &fakeProm{rules: [][2]any{{[]string{"restarts", `"worker-.*"`}, 4.0}}}
	s := &Scanner{Forge: copyForge{repo}, Source: prom}
	rep, err := s.Scan(context.Background(), trigger("set-probe", map[string]any{"probe": "liveness", "path": "/healthz"}, "api"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != 1 {
		t.Fatalf("findings %+v", rep.Findings)
	}
	f := rep.Findings[0]
	if f.Workload != "worker" || f.Container != "worker" || f.Severity != Active || !contains(f.Checks, "liveness-path-differs") || !contains(f.Checks, "liveness-too-aggressive") {
		t.Fatalf("finding %+v", f)
	}
	if f.Fix == nil || f.Fix.Op != "set-probe" || f.Fix.Fields["path"] != "/healthz" || f.Fix.Fields["probe"] != "liveness" || f.Fix.Fields["period_seconds"] != 10.0 {
		t.Fatalf("fix %+v (%s)", f.Fix, f.FixNote)
	}
	for _, w := range []string{"storefront-zoo/web", "storefront-zoo/postgres", "storefront-zoo/report"} {
		if !contains(rep.Clean, w) {
			t.Errorf("%s not clean: %v", w, rep.Clean)
		}
	}
	if md := rep.Markdown(); !strings.Contains(md, "横向扫描") || !strings.Contains(md, "storefront-zoo/worker") || !strings.Contains(md, "path=/healthz") {
		t.Errorf("markdown:\n%s", md)
	}
}

func TestProbeHealthyRepoNoFindings(t *testing.T) {
	repo := zooRepo(t, nil)
	s := &Scanner{Forge: copyForge{repo}, Source: &fakeProm{}}
	rep, err := s.Scan(context.Background(), trigger("set-probe", map[string]any{"probe": "liveness", "path": "/healthz"}, "api"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != 0 || len(rep.Clean) != 4 {
		t.Fatalf("findings %+v clean %v", rep.Findings, rep.Clean)
	}
}

func TestMemoryTwin(t *testing.T) {
	// worker was fixed to 64Mi; api runs at 22Mi with a 19Mi peak (86%); web is fine (19Mi of 64Mi)
	repo := zooRepo(t, map[string][][2]string{
		"storefront/base/api.yaml": {{"limits: { cpu: 200m, memory: 64Mi }", "limits: { cpu: 200m, memory: 22Mi }"}},
	})
	prom := &fakeProm{rules: [][2]any{
		{[]string{"container_memory_working_set_bytes", `"api-.*"`}, 19.0 * (1 << 20)},
		{[]string{"container_memory_working_set_bytes", `"web-.*"`}, 19.0 * (1 << 20)},
		{[]string{"container_memory_working_set_bytes", `"postgres-.*"`}, 36.0 * (1 << 20)},
	}}
	s := &Scanner{Forge: copyForge{repo}, Source: prom, Scope: "namespace"}
	rep, err := s.Scan(context.Background(), trigger("set-resources", map[string]any{"container": "worker", "limits.memory": "64Mi"}, "worker"), map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != 1 {
		t.Fatalf("findings %+v", rep.Findings)
	}
	f := rep.Findings[0]
	if f.Workload != "api" || f.Severity != Active || !contains(f.Checks, "memory-near-limit") || !contains(f.Checks, "memory-limit-below-floor") {
		t.Fatalf("finding %+v", f)
	}
	if f.Fix == nil || f.Fix.Fields["limits.memory"] != "64Mi" || f.Fix.Fields["requests.memory"] != nil {
		t.Fatalf("fix %+v %s", f.Fix, f.FixNote)
	}
	if !contains(rep.Clean, "storefront-zoo/web") || !contains(rep.Clean, "storefront-zoo/postgres") || !contains(rep.Clean, "storefront-zoo/report") {
		t.Fatalf("clean %v", rep.Clean)
	}
}

func TestMemoryFixBoundedAndHandled(t *testing.T) {
	// 4Mi: below the floor; the fix may grow at most 10x (40Mi → rounded down to a 16Mi step = 32Mi)
	repo := zooRepo(t, map[string][][2]string{
		"storefront/base/web.yaml": {{"requests: { cpu: 20m, memory: 16Mi }\n            limits: { cpu: 200m, memory: 64Mi }", "requests: { cpu: 20m, memory: 4Mi }\n            limits: { cpu: 200m, memory: 4Mi }"}},
	})
	s := &Scanner{Forge: copyForge{repo}} // no metrics: manifest checks only
	rep, err := s.Scan(context.Background(), trigger("set-resources", map[string]any{"limits.memory": "64Mi"}, "worker"), map[string]string{"storefront-zoo/web": "inc-web"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Workload != "web" || rep.Findings[0].Handled != "inc-web" || rep.Findings[0].Severity != Latent {
		t.Fatalf("findings %+v", rep.Findings)
	}
	if fx := rep.Findings[0].Fix; fx == nil || fx.Fields["limits.memory"] != "32Mi" {
		t.Fatalf("fix %+v", fx)
	}
}

func TestReplicasAndScope(t *testing.T) {
	// a second environment would be in the repo scope; worker has 1 replica but no Service (not exposed)
	repo := zooRepo(t, map[string][][2]string{
		"storefront/base/api.yaml": {{"replicas: 2", "replicas: 1"}},
	})
	s := &Scanner{Forge: copyForge{repo}}
	rep, err := s.Scan(context.Background(), trigger("set-replicas", nil, "web"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Workload != "api" || rep.Findings[0].Fix == nil || rep.Findings[0].Fix.Value != 2.0 {
		t.Fatalf("findings %+v", rep.Findings)
	}
	if !contains(rep.Clean, "storefront-zoo/worker") || !contains(rep.Clean, "storefront-zoo/postgres") {
		t.Fatalf("clean %v", rep.Clean)
	}
}

func TestCPUNeedsMetrics(t *testing.T) {
	repo := zooRepo(t, nil)
	tr := trigger("set-resources", map[string]any{"limits.cpu": "400m"}, "api")
	tr.Category = "cpu_saturation"
	rep, err := (&Scanner{Forge: copyForge{repo}}).Scan(context.Background(), tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != 0 || len(rep.Skipped) == 0 {
		t.Fatalf("no metrics: %+v", rep)
	}
	prom := &fakeProm{rules: [][2]any{{[]string{"cfs_throttled", `"web-.*"`}, 0.6}}}
	rep, err = (&Scanner{Forge: copyForge{repo}, Source: prom}).Scan(context.Background(), tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Workload != "web" || rep.Findings[0].Fix.Fields["limits.cpu"] != "400m" {
		t.Fatalf("findings %+v", rep.Findings)
	}
}

func TestClasses(t *testing.T) {
	cases := []struct {
		op     string
		fields map[string]any
		want   string
	}{
		{"set-probe", nil, "probe"},
		{"set-resources", map[string]any{"limits.memory": "1Gi"}, "memory"},
		{"set-resources", map[string]any{"limits.cpu": "1", "limits.memory": "1Gi"}, "memory,cpu"},
		{"scale-out", nil, "replicas"},
		{"rollback", nil, ""},
	}
	for _, c := range cases {
		got := strings.Join(Classes("x", contract.FixSpec{Plugin: "gitops", Op: c.op, Fields: c.fields}), ",")
		if got != c.want {
			t.Errorf("%s %v: %q, want %q", c.op, c.fields, got, c.want)
		}
	}
	if len(Classes("x", contract.FixSpec{Plugin: "api-factory", Op: "set"})) != 0 {
		t.Error("non-gitops fix")
	}
}
