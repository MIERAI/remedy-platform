package server

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/context/kubestate"
	"github.com/MIERAI/remedy-platform/internal/context/recentchange"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/deploc"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// dep_localization: off without the block (no provider, no stage); its needs and values are checked.
func TestDepLocConfig(t *testing.T) {
	const ks = "kube_state: {kubeconfig: /k}\n"
	const ws = "workload_spec: true\n"
	for _, tc := range []struct{ name, body, err string }{
		{"off", ks + ws, ""},
		{"on", ks + ws + "dep_localization: {}\n", ""},
		{"on with source", ks + ws + "dep_localization: {source: prometheus, where: caller, max_depth: 3}\n", ""},
		{"without kube_state", ws + "dep_localization: {}\n", "needs kube_state and workload_spec"},
		{"without workload_spec", ks + "dep_localization: {}\n", "needs kube_state and workload_spec"},
		{"unknown source", ks + ws + "dep_localization: {source: nope}\n", `dep_localization.source "nope" is not a source`},
		{"bad where", ks + ws + "dep_localization: {where: x}\n", "suspect or caller"},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
			continue
		}
		if err != nil {
			continue
		}
		on := tc.name != "off"
		if (len(c.modelFreeStages()) > 0) != on {
			t.Errorf("%s: stage built = %v", tc.name, !on)
		}
		live := kubestate.Kubectl{Kubeconfig: "/k"}
		proms := map[string]*prometheus.Source{"prometheus": {}}
		p := c.depLocProvider(&fakeForge{}, live, proms, &recentchange.Provider{})
		if (p != nil) != on {
			t.Errorf("%s: provider built = %v", tc.name, p != nil)
		}
		if p != nil && (p.Prom != nil) != strings.Contains(tc.body, "source: prometheus") {
			t.Errorf("%s: prom %v", tc.name, p.Prom)
		}
		if p != nil && c.depLocProvider(nil, live, proms, nil) != nil {
			t.Errorf("%s: a provider without a forge", tc.name)
		}
	}
}

// The stage the engine gets concludes from the provider's labels.
func TestDepLocStage(t *testing.T) {
	c, err := loadYAML(t, labBase+"kube_state: {kubeconfig: /k}\nworkload_spec: true\nvocab: v0.2\ndep_localization: {}\n")
	if err != nil {
		t.Fatal(err)
	}
	s := contract.Symptom{ID: "i", Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web",
		Labels: map[string]string{deploc.LabelVerdict: deploc.VerdictSuspect, deploc.LabelSuspect: "StatefulSet/postgres", deploc.LabelSignals: "image_pull", deploc.LabelPath: "web>postgres"}}}
	d, ok := c.depLocStage()(s)
	if !ok || d.Target.Name != "postgres" || d.Conclusion.Where != "image" || d.Conclusion.CulpritObject != "StatefulSet/shop/postgres" {
		t.Fatalf("%v %+v %+v", ok, d.Target, d.Conclusion)
	}
}
