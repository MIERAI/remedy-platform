package server

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/propose"
)

// shippedConfigs: the configurations this repository ships (the production-sized example and the zoo's two templates).
var shippedConfigs = []string{"../../deploy/remedy.pr.example.yaml", "../../e2e/zoo/remedy.zoo.yaml", "../../e2e/zoo/remedy.zoo.escalate.yaml"}

func shippedDefaults(t *testing.T, f string) map[string]contract.VerifySpec {
	t.Helper()
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Verify VerifyConfig `yaml:"verify"`
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		t.Fatalf("%s: %v", f, err)
	}
	return c.Verify.Defaults
}

// Every place a gitops fix can be proposed for (a revert-change, a resync, a template fix: axisrules.ExpectedIn = pr
// with the revert switches on) has a verify default in every shipped configuration, for any category name the
// conclusion carries (the default is found through axisrules.VerifyCategories). Without one the fix is report-only
// ("no verify spec"): the hosts-file revert of 2026-12-16 stopped there (config_regression / network_issue, where
// network). Left out: spec (api-factory: its rules bring their own verify) and a resync of code / of no place (the
// drift-resync rule brings its own; an AI resync there needs verify.fallback).
func TestShippedConfigsVerifyEveryFixPlace(t *testing.T) {
	x := axisrules.Fixes{RevertNetworkFields: true}
	var places []decide.Where
	for _, w := range decide.VocabV03.Wheres() {
		if w == decide.Spec {
			continue
		}
		for _, o := range []decide.Origin{decide.GitopsChange, ""} {
			if axisrules.ExpectedIn(x, decide.TierDefault, decide.Axes{Where: w, Origin: o}, true) == "pr" {
				places = append(places, w)
				break
			}
		}
	}
	// image: a revert-change when the repository commit is known and is not an image change (revertable); ExpectedIn
	// scores the usual image fault (rollback)
	places = append(places, decide.Image)
	if len(places) < 9 {
		t.Fatalf("places %v", places)
	}
	cats := []string{"config_regression", "network_issue", "unknown", "runtime_config_value", "dependency_failure"}
	for _, f := range shippedConfigs {
		d := shippedDefaults(t, f)
		for _, w := range places {
			for _, cat := range cats {
				found := false
				for _, c := range axisrules.VerifyCategories(cat, string(w)) {
					_, found = d[c]
					if found {
						break
					}
				}
				if !found {
					t.Errorf("%s: no verify default reaches %s / %s (%v)", f, cat, w, axisrules.VerifyCategories(cat, string(w)))
				}
			}
		}
		for _, cat := range []string{"probe_misconfiguration", "resource_limit_misconfiguration", "cpu_saturation", "traffic_spike"} {
			if _, ok := d[cat]; !ok { // the categories with model-filled template fixes (decide.Policies)
				t.Errorf("%s: no verify default for template category %s", f, cat)
			}
		}
	}
}

// The 2026-12-16 hosts-file run: the platform decided to revert the commit (config_regression, then network_issue;
// where network) and stopped at "no verify spec". With the zoo template both now get the network default, expanded for
// the recorded symptom.
func TestZooVerifiesNetworkRevert(t *testing.T) {
	d := shippedDefaults(t, "../../e2e/zoo/remedy.zoo.yaml")
	s := contract.Symptom{Kind: "latency-burn", Source: "prometheus-alerts",
		Target: contract.Target{Kind: "k8s-workload", Name: "web", Namespace: "storefront-zoob"},
		Labels: map[string]string{"alertname": "ErrorBudgetBurn", "namespace": "storefront-zoob", "slo": "web-latency", "workload": "web"}}
	for _, cat := range []string{"config_regression", "network_issue"} {
		p := &contract.Proposal{Category: cat, Where: "network", Change: contract.FixSpec{Plugin: "gitops", Op: "revert-change"}}
		if err := propose.DefaultVerify(p, s, d); err != nil || p.Verify == nil {
			t.Fatalf("%s: %+v %v", cat, p.Verify, err)
		}
		if want := `max(ALERTS{alertname="ErrorBudgetBurn",alertstate="firing",namespace="storefront-zoob"}) or vector(0)`; p.Verify.Query != want || p.Verify.Expect != "== 0" {
			t.Errorf("%s: %+v", cat, p.Verify)
		}
	}
}

func TestVerifyFallbackConfig(t *testing.T) {
	c, err := LoadConfig(writeConfig(t, "verify: {trigger: true, fallback: {source: prometheus, within: 3d, hold: 6h}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	pr, err := DefaultWiring().Proposer(c, newStore(), &fakeForge{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fb := pr.(*ProposeAdapter).P.FallbackVerify; fb == nil || fb.Source != "prometheus" || fb.Within != "3d" || fb.Hold != "6h" {
		t.Fatalf("wiring %+v", fb)
	}
	c, err = LoadConfig(writeConfig(t, "verify: {trigger: true}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if pr, _ := DefaultWiring().Proposer(c, newStore(), &fakeForge{}, nil); pr.(*ProposeAdapter).P.FallbackVerify != nil {
		t.Fatal("default must be off")
	}
	bad := map[string]string{
		"no trigger":   "verify: {fallback: {source: prometheus, within: 3d}}",
		"no health":    "verify: {trigger: true, workload_health: false, fallback: {source: prometheus, within: 3d}}",
		"source":       "verify: {trigger: true, fallback: {source: loki, within: 3d}}",
		"no within":    "verify: {trigger: true, fallback: {source: prometheus}}",
		"short within": "verify: {trigger: true, fallback: {source: prometheus, within: 1h, hold: 2h}}",
	}
	want := map[string]string{"no trigger": "needs verify.trigger", "no health": "needs verify.trigger", "source": `source "loki"`,
		"no within": "within are required", "short within": "must be longer"}
	for name, body := range bad {
		if _, err := LoadConfig(writeConfig(t, body+"\n")); err == nil || !strings.Contains(err.Error(), want[name]) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
