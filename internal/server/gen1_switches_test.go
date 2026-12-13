package server

import (
	"strings"
	"testing"
)

// recent_change.config_refs / facts_only and action_policy.allow: off unless set; config_refs needs workload_spec;
// the allow-list is checked at load.
func TestGen1DefectSwitchesConfig(t *testing.T) {
	const rc = "recent_change: {source: prometheus%s}\n"
	for _, tc := range []struct {
		name, body, err string
		refs, facts     bool
		allow           bool
	}{
		{"off", strings.Replace(rc, "%s", "", 1), "", false, false, false},
		{"facts_only", strings.Replace(rc, "%s", ", facts_only: true", 1), "", false, true, false},
		{"config_refs without workload_spec", strings.Replace(rc, "%s", ", config_refs: true", 1), "needs workload_spec", false, false, false},
		{"config_refs", "workload_spec: true\n" + strings.Replace(rc, "%s", ", config_refs: true", 1), "", true, false, false},
		{"allow", "action_policy: {allow: {min_confidence: 0.8, needs_human: true, rules: [{where: runtime_config, actions: []}], default: [revert, fix]}}\n", "", false, false, true},
		{"allow: unknown action", "action_policy: {allow: {rules: [{where: runtime_config, actions: [merge]}]}}\n", "unknown action", false, false, false},
		{"allow: unknown where", "action_policy: {allow: {rules: [{where: nowhere, actions: []}]}}\n", "unknown where", false, false, false},
		{"allow: threshold", "action_policy: {allow: {min_confidence: 2}}\n", "0..1", false, false, false},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
			continue
		}
		if err != nil {
			continue
		}
		if r := c.RecentChange; r != nil && (r.ConfigRefs != tc.refs || r.FactsOnly != tc.facts) {
			t.Errorf("%s: %+v", tc.name, r)
		}
		if (c.AllowPolicy() != nil) != tc.allow {
			t.Errorf("%s: allow %+v", tc.name, c.AllowPolicy())
		}
	}
	c, err := loadYAML(t, labBase+"action_policy: {allow: {min_confidence: 0.8, rules: [{where: runtime_config, actions: []}]}}\n")
	if err != nil {
		t.Fatal(err)
	}
	if p := c.AllowPolicy(); p.MinConfidence != 0.8 || len(p.Rules) != 1 || p.Rules[0].Where != "runtime_config" {
		t.Errorf("%+v", p)
	}
}
