package server

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func loadYAML(t *testing.T, body string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "remedy.yaml")
	if err := os.WriteFile(p, []byte(withMode(body)), 0o644); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(p)
}

// withMode: test configs written before mode became required are PR-mode configs.
func withMode(body string) string {
	if strings.HasPrefix(body, "mode:") || strings.Contains(body, "\nmode:") {
		return body
	}
	return "mode: pr\n" + body
}

const labBase = "sources: {prometheus: {type: prometheus, url: 'http://x'}}\nrules: [r]\n"

func TestLabBypassNeedsLabAndPR(t *testing.T) {
	for _, tc := range []struct {
		body, err string
	}{
		{"gate: {lab_bypass: true}\n", "lab: true"},
		{"lab: true\nmode: report-only\nreports: r\ngate: {lab_bypass: true}\n", "only with mode pr"},
		{"lab: true\ndata_class: synthetic\ngate: {lab_bypass: true}\n", ""},
		{"lab: true\nmode: pr\ndata_class: synthetic\ngate: {lab_bypass: true}\n", ""},
		// lab_bypass needs synthetic data: data_class unset (= production), production or personal is refused
		{"lab: true\ngate: {lab_bypass: true}\n", "needs data_class: synthetic (it is production"},
		{"lab: true\ndata_class: production\ngate: {lab_bypass: true}\n", "needs data_class: synthetic (it is production"},
		{"lab: true\ndata_class: personal\ngate: {lab_bypass: true}\n", "needs data_class: synthetic (it is personal"},
		{"workload_repos: [{namespace: 'a-(', repo: /r}]\n", "namespace"},
		{"workload_repos: [{namespace: 'a-.*'}]\n", "required"},
		{"verify: {hold: 2m}\n", "lab environments only"},
		{"lab: true\ndata_class: synthetic\nverify: {hold: 2m, within: 10m}\n", ""},
		{"lab: true\nverify: {hold: 2m}\n", "needs data_class: synthetic (it is production"},
		{"lab: true\ndata_class: personal\nverify: {within: 10m}\n", "needs data_class: synthetic (it is personal"},
	} {
		_, err := loadYAML(t, labBase+tc.body)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%q: err = %v, want %q", tc.body, err, tc.err)
		}
	}
}

type denyGate struct{}

func (denyGate) Allow(context.Context, string, contract.Layer, string) (bool, string, error) {
	return false, "样本不足", nil
}

func TestLabBypassGate(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c, err := loadYAML(t, labBase)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.gate(denyGate{}, log).(denyGate); !ok {
		t.Fatal("without lab_bypass the gate must be unchanged")
	}
	c, err = loadYAML(t, labBase+"lab: true\ndata_class: synthetic\ngate: {lab_bypass: true}\n")
	if err != nil {
		t.Fatal(err)
	}
	g := c.gate(denyGate{}, log)
	for _, tc := range []struct {
		layer contract.Layer
		want  bool
	}{{contract.L1Config, true}, {contract.L0NoFix, true}, {contract.L2Spec, true}, {contract.L3Code, false}, {contract.L4Factory, false}} {
		ok, why, err := g.Allow(context.Background(), "x", tc.layer, "ai")
		if err != nil || ok != tc.want {
			t.Errorf("%s: ok = %v (%s), want %v", tc.layer, ok, why, tc.want)
		}
		if ok && !strings.Contains(why, "lab_bypass") {
			t.Errorf("%s: reason must say lab_bypass: %s", tc.layer, why)
		}
	}
}

func TestWorkloadRepos(t *testing.T) {
	c, err := loadYAML(t, labBase+"workload_repos:\n  - {namespace: 'storefront-.*', repo: gitops}\n  - {namespace: '.*', repo: owner/name}\n")
	if err != nil {
		t.Fatal(err)
	}
	p := c.workloadRepos()
	for _, tc := range []struct {
		target contract.Target
		want   string
	}{
		{contract.Target{Kind: "k8s-workload", Namespace: "storefront-zoo", Name: "api"}, c.Path("gitops")},
		{contract.Target{Kind: "k8s-workload", Namespace: "other", Name: "api"}, "owner/name"},
		{contract.Target{Kind: "k8s-workload", Namespace: "storefront-zoo", Repo: "/kept"}, "/kept"},
		{contract.Target{Kind: "factory-api", Namespace: "storefront-zoo"}, ""},
	} {
		s := contract.Symptom{Target: tc.target}
		if err := p.Enrich(context.Background(), &s); err != nil || s.Target.Repo != tc.want {
			t.Errorf("%+v: repo = %q (%v), want %q", tc.target, s.Target.Repo, err, tc.want)
		}
	}
	if c, _ := loadYAML(t, labBase); c.workloadRepos() != nil {
		t.Error("no workload_repos: no provider")
	}
}

func TestLabBypassMitigationAndModel(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c, err := loadYAML(t, labBase+"lab: true\ndata_class: synthetic\ngate: {lab_bypass: true}\n")
	if err != nil {
		t.Fatal(err)
	}
	g := c.gate(denyGate{}, log).(*labBypassGate)
	if ok, why, _ := g.AllowMitigationModel(context.Background(), "gitops/rollback", "ai", "m"); !ok || !strings.Contains(why, "lab_bypass") {
		t.Errorf("mitigation: %v %s", ok, why)
	}
	if ok, _, _ := g.AllowModel(context.Background(), "x", contract.L3Code, "ai", "m"); ok {
		t.Error("L3 must stay report-only")
	}
	if ok, _, _ := g.AllowModel(context.Background(), "x", contract.L1Config, "ai", "m"); !ok {
		t.Error("L1 bypassed")
	}
}
