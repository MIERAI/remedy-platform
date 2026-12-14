package decide_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/MIERAI/remedy-platform/contracts"
	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

// The four tables as package ai had them before they moved here (main 0b93b88 / 9ba963f). Step 1 must not
// change any of them; every 1.1 category is checked, not only the ones with an entry.
var (
	wantTemplates = map[string][]string{
		"probe_misconfiguration":          {"set-probe", "restore-probe"},
		"resource_limit_misconfiguration": {"set-resources"},
		"cpu_saturation":                  {"set-cpu"},
		"traffic_spike":                   {"set-replicas"},
	}
	wantMitigation = map[string]string{"bad_deployment": "rollback", "image_config_error": "rollback"}
	wantManual     = map[string]bool{"auth_credential_failure": true}
	wantResync     = map[string]bool{"config_drift": true}
)

func TestPoliciesUnchangedForEveryCategory(t *testing.T) {
	drift := contract.Symptom{Target: contract.Target{Labels: map[string]string{
		"remedy_k8s_drift": "1", "remedy_k8s_drift_kind": "Deployment", "remedy_k8s_drift_name": "web"}}}
	for _, c := range ai.CategoryNames() {
		if got := decide.FixTemplates()[c]; !reflect.DeepEqual(got, wantTemplates[c]) {
			t.Errorf("%s: templates %v, want %v", c, got, wantTemplates[c])
		}
		if got := ai.FixTemplates[c]; !reflect.DeepEqual(got, wantTemplates[c]) {
			t.Errorf("%s: ai.FixTemplates %v, want %v", c, got, wantTemplates[c])
		}
		if got := ai.HasTemplates(c); got != (len(wantTemplates[c]) > 0) {
			t.Errorf("%s: HasTemplates %v", c, got)
		}
		if got := ai.MitigationTemplates[c]; got != wantMitigation[c] {
			t.Errorf("%s: mitigation %q, want %q", c, got, wantMitigation[c])
		}
		if got := ai.ManualCategories[c]; got != wantManual[c] {
			t.Errorf("%s: manual %v, want %v", c, got, wantManual[c])
		}
		if got := ai.ManualAction(c) != ""; got != wantManual[c] {
			t.Errorf("%s: manual action present = %v", c, got)
		}
		for _, l := range []contract.Layer{contract.L0NoFix, contract.L1Config, contract.L3Code} {
			f := ai.PlatformFix(decide.TierDefault, &contract.Conclusion{Category: c, Layer: l}, drift)
			if (f != nil) != wantResync[c] {
				t.Errorf("%s/%s: platform fix %+v", c, l, f)
			}
			if f != nil && (f.Plugin != "gitops" || f.Op != "resync" || f.Fields["kind"] != "Deployment" || f.Fields["name"] != "web") {
				t.Errorf("%s: platform fix %+v", c, f)
			}
			if ai.PlatformFix(decide.TierDefault, &contract.Conclusion{Category: c, Layer: l}, contract.Symptom{}) != nil {
				t.Errorf("%s: platform fix without drift facts", c)
			}
		}
	}
	// no table names a category outside the vocabulary
	for c := range decide.Policies {
		if _, ok := ai.Categories[c]; !ok {
			t.Errorf("policy for %q, not a category", c)
		}
	}
	if ai.PlatformFix(decide.TierDefault, nil, drift) != nil {
		t.Error("nil conclusion")
	}
	// drift facts must name exactly one object
	for _, l := range []map[string]string{
		{"remedy_k8s_drift": "2", "remedy_k8s_drift_kind": "Deployment", "remedy_k8s_drift_name": "web"},
		{"remedy_k8s_drift": "1", "remedy_k8s_drift_name": "web"},
		{"remedy_k8s_drift": "1", "remedy_k8s_drift_kind": "Deployment"},
	} {
		if ai.PlatformFix(decide.TierDefault, &contract.Conclusion{Category: "config_drift"}, contract.Symptom{Target: contract.Target{Labels: l}}) != nil {
			t.Errorf("platform fix from %v", l)
		}
	}
}

func TestLegacyAxes(t *testing.T) {
	for _, c := range ai.CategoryNames() {
		if _, isNew := axisrules.NewCategories[c]; isNew {
			continue
		}
		a, ok := axisrules.Legacy[c]
		if !ok {
			t.Errorf("category %s has no axes", c)
			continue
		}
		if a.Where != "" && !decide.ValidWhere(string(a.Where)) || a.Origin != "" && !decide.ValidOrigin(string(a.Origin)) {
			t.Errorf("%s: bad axes %+v", c, a)
		}
		if axisrules.LegacyName(c) != c {
			t.Errorf("%s: legacy name %s", c, axisrules.LegacyName(c))
		}
	}
	for c := range axisrules.Legacy {
		if _, ok := ai.Categories[c]; !ok || axisrules.NewCategories[c].Legacy != "" {
			t.Errorf("axes for %q, not a category", c)
		}
	}
	for n, nc := range axisrules.NewCategories {
		if _, ok := axisrules.Legacy[n]; ok {
			t.Errorf("new name %s is also a 1.1 category", n)
		}
		if _, ok := ai.Categories[n]; !ok {
			t.Errorf("new name %s is not in the model's vocabulary", n)
		}
		if _, ok := ai.Categories[nc.Legacy]; !ok {
			t.Errorf("new name %s: legacy %s is not a category", n, nc.Legacy)
		}
		if axisrules.LegacyName(n) != nc.Legacy || nc.Desc == "" {
			t.Errorf("new name %s: %+v", n, nc)
		}
		if a, ok := axisrules.AxesOf(n); !ok || a != nc.Axes || a.Where == "" && a.Origin == "" {
			t.Errorf("new name %s: axes %+v", n, a)
		}
		// a new name has no category policy: its action follows from its axes
		if !reflect.DeepEqual(decide.For(n), decide.Policy{}) {
			t.Errorf("new name %s: own policy %+v", n, decide.For(n))
		}
	}
	if _, ok := axisrules.AxesOf("no-such-category"); ok {
		t.Error("AxesOf accepted an unknown name")
	}
}

// The diagnosis schema lists the same axis values as this package (every place of the newest vocabulary: a
// diagnosis written with the vocabulary switch on must validate too).
func TestSchemaAxisEnums(t *testing.T) {
	data, err := contracts.FS.ReadFile("diagnosis.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var root struct {
		Defs map[string]struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	p := root.Defs["Conclusion"].Properties
	var ws, os []string
	for _, w := range decide.VocabV03.Wheres() {
		ws = append(ws, string(w))
	}
	for _, o := range decide.Origins {
		os = append(os, string(o))
	}
	if !reflect.DeepEqual(p["where"].Enum, ws) {
		t.Errorf("schema where %v, want %v", p["where"].Enum, ws)
	}
	if !reflect.DeepEqual(p["origin"].Enum, os) {
		t.Errorf("schema origin %v, want %v", p["origin"].Enum, os)
	}
}

// config_regression implies no where: its 1.1 category follows the conclusion's where, bad_deployment otherwise.
func TestLegacyNameForWhere(t *testing.T) {
	want := map[decide.Where]string{
		decide.StartupConfig: "crash_loop_bad_config",
		decide.RuntimeConfig: "crash_loop_bad_config",
		decide.Resources:     "resource_limit_misconfiguration",
		decide.Probe:         "probe_misconfiguration",
		decide.Scheduling:    "scheduling_failure",
		decide.Image:         "image_config_error",
	}
	for _, w := range decide.Wheres {
		exp, ok := want[w]
		if !ok {
			exp = "bad_deployment"
		}
		if got := axisrules.LegacyNameFor("config_regression", string(w)); got != exp {
			t.Errorf("config_regression / %s: %s, want %s", w, got, exp)
		}
		// a name with a where of its own, and a 1.1 name, ignore the conclusion's where
		if got := axisrules.LegacyNameFor("runtime_config_value", string(w)); got != "crash_loop_bad_config" {
			t.Errorf("runtime_config_value / %s: %s", w, got)
		}
		if got := axisrules.LegacyNameFor("bad_deployment", string(w)); got != "bad_deployment" {
			t.Errorf("bad_deployment / %s: %s", w, got)
		}
	}
	if got := axisrules.LegacyNameFor("config_regression", ""); got != "bad_deployment" || axisrules.LegacyName("config_regression") != got {
		t.Errorf("config_regression without a where: %s", got)
	}
	for w, c := range want {
		if _, ok := ai.Categories[c]; !ok {
			t.Errorf("%s: %s is not a category", w, c)
		}
	}
}

func TestVerifyCategoriesByWhere(t *testing.T) {
	for _, c := range []struct {
		cat, where string
		want       []string
	}{
		{"config_regression", "probe", []string{"config_regression", "probe_misconfiguration"}},
		{"config_regression", "startup_config", []string{"config_regression", "crash_loop_bad_config"}},
		{"config_regression", "image", []string{"config_regression", "image_config_error"}},
		{"config_regression", "code", []string{"config_regression", "bad_deployment"}},
		{"bad_deployment", "image", []string{"bad_deployment", "image_config_error"}},
		{"config_regression", "observability", []string{"config_regression", "bad_deployment", "observability_gap"}},
		{"observability_gap", "observability", []string{"observability_gap"}},
		{"runtime_config_value", "resources", []string{"runtime_config_value", "crash_loop_bad_config", "resource_limit_misconfiguration"}},
		{"probe_misconfiguration", "probe", []string{"probe_misconfiguration"}},
	} {
		if got := axisrules.VerifyCategories(c.cat, c.where); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s/%s: %v, want %v", c.cat, c.where, got, c.want)
		}
	}
}
