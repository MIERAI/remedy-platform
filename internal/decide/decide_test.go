package decide_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/MIERAI/remedy-platform/contracts"
	"github.com/MIERAI/remedy-platform/internal/ai"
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
			f := ai.PlatformFix(&contract.Conclusion{Category: c, Layer: l}, drift)
			if (f != nil) != wantResync[c] {
				t.Errorf("%s/%s: platform fix %+v", c, l, f)
			}
			if f != nil && (f.Plugin != "gitops" || f.Op != "resync" || f.Fields["kind"] != "Deployment" || f.Fields["name"] != "web") {
				t.Errorf("%s: platform fix %+v", c, f)
			}
			if ai.PlatformFix(&contract.Conclusion{Category: c, Layer: l}, contract.Symptom{}) != nil {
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
	if ai.PlatformFix(nil, drift) != nil {
		t.Error("nil conclusion")
	}
	// drift facts must name exactly one object
	for _, l := range []map[string]string{
		{"remedy_k8s_drift": "2", "remedy_k8s_drift_kind": "Deployment", "remedy_k8s_drift_name": "web"},
		{"remedy_k8s_drift": "1", "remedy_k8s_drift_name": "web"},
		{"remedy_k8s_drift": "1", "remedy_k8s_drift_kind": "Deployment"},
	} {
		if ai.PlatformFix(&contract.Conclusion{Category: "config_drift"}, contract.Symptom{Target: contract.Target{Labels: l}}) != nil {
			t.Errorf("platform fix from %v", l)
		}
	}
}

func TestLegacyAxes(t *testing.T) {
	for _, c := range ai.CategoryNames() {
		if _, isNew := decide.NewCategories[c]; isNew {
			continue
		}
		a, ok := decide.Legacy[c]
		if !ok {
			t.Errorf("category %s has no axes", c)
			continue
		}
		if a.Where != "" && !decide.ValidWhere(string(a.Where)) || a.Origin != "" && !decide.ValidOrigin(string(a.Origin)) {
			t.Errorf("%s: bad axes %+v", c, a)
		}
		if decide.LegacyName(c) != c {
			t.Errorf("%s: legacy name %s", c, decide.LegacyName(c))
		}
	}
	for c := range decide.Legacy {
		if _, ok := ai.Categories[c]; !ok || decide.NewCategories[c].Legacy != "" {
			t.Errorf("axes for %q, not a category", c)
		}
	}
	for n, nc := range decide.NewCategories {
		if _, ok := decide.Legacy[n]; ok {
			t.Errorf("new name %s is also a 1.1 category", n)
		}
		if _, ok := ai.Categories[n]; !ok {
			t.Errorf("new name %s is not in the model's vocabulary", n)
		}
		if _, ok := ai.Categories[nc.Legacy]; !ok {
			t.Errorf("new name %s: legacy %s is not a category", n, nc.Legacy)
		}
		if decide.LegacyName(n) != nc.Legacy || nc.Desc == "" {
			t.Errorf("new name %s: %+v", n, nc)
		}
		if a, ok := decide.AxesOf(n); !ok || a != nc.Axes || a.Where == "" && a.Origin == "" {
			t.Errorf("new name %s: axes %+v", n, a)
		}
		// a new name has no category policy: its action follows from its axes
		if !reflect.DeepEqual(decide.For(n), decide.Policy{}) {
			t.Errorf("new name %s: own policy %+v", n, decide.For(n))
		}
	}
	if _, ok := decide.AxesOf("no-such-category"); ok {
		t.Error("AxesOf accepted an unknown name")
	}
}

// The diagnosis schema lists the same axis values as this package.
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
	for _, w := range decide.Wheres {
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
