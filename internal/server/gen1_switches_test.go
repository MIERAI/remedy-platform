package server

import (
	"strings"
	"testing"
)

// action_policy.allow: off unless set; the allow-list is checked at load. The removed options (ai.challenge,
// recent_change.config_refs / facts_only) are refused with the reason, not ignored.
func TestGen1DefectSwitchesConfig(t *testing.T) {
	const rc = "recent_change: {source: prometheus%s}\n"
	for _, tc := range []struct {
		name, body, err string
		allow           bool
	}{
		{"off", strings.Replace(rc, "%s", "", 1), "", false},
		{"facts_only removed", strings.Replace(rc, "%s", ", facts_only: true", 1), "recent_change.facts_only: option removed", false},
		{"facts_only false removed", strings.Replace(rc, "%s", ", facts_only: false", 1), "recent_change.facts_only: option removed", false},
		{"config_refs removed", "workload_spec: true\n" + strings.Replace(rc, "%s", ", config_refs: true", 1), "recent_change.config_refs: option removed", false},
		{"challenge removed", "ai: {challenge: revise}\n", "ai.challenge: option removed", false},
		{"revert_only_cause without workload_spec", "fixes_2026_12_14: {revert_only_cause: true}\n", "revert_only_cause needs workload_spec", false},
		{"revert_only_cause", "workload_spec: true\nfixes_2026_12_14: {revert_only_cause: true}\n", "", false},
		{"allow", "action_policy: {allow: {min_confidence: 0.8, needs_human: true, rules: [{where: runtime_config, actions: []}], default: [revert, fix]}}\n", "", true},
		{"allow: unknown action", "action_policy: {allow: {rules: [{where: runtime_config, actions: [merge]}]}}\n", "unknown action", false},
		{"allow: unknown where", "action_policy: {allow: {rules: [{where: nowhere, actions: []}]}}\n", "unknown where", false},
		{"allow: threshold", "action_policy: {allow: {min_confidence: 2}}\n", "0..1", false},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
			continue
		}
		if err != nil {
			continue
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
