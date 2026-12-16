package server

import (
	"strings"
	"testing"
)

// The options removed on 2026-12-16 (ai.samples, consistency, peer_diff; design §6.34): a config that still sets one
// fails to load with an error naming the key and the removal — whatever the value, also one that turned nothing on.
// The same config without the key loads.
func TestRemoved20261216Options(t *testing.T) {
	const ai = "ai: {model: m, sources: [prometheus]%s}\n"
	for _, tc := range []struct{ name, body, key string }{
		{"samples > 1", strings.Replace(ai, "%s", ", samples: 3", 1), "ai.samples"},
		{"samples 1", strings.Replace(ai, "%s", ", samples: 1", 1), "ai.samples"},
		{"consistency", "consistency: {source: prometheus}\n", "consistency"},
		{"consistency empty", "consistency: {}\n", "consistency"},
		{"peer_diff", "kube_state: {kubeconfig: /k}\npeer_diff: {enabled: true}\n", "peer_diff"},
		{"peer_diff off", "peer_diff: {enabled: false}\n", "peer_diff"},
	} {
		_, err := loadYAML(t, labBase+tc.body)
		if err == nil {
			t.Errorf("%s: loaded, want refused", tc.name)
			continue
		}
		if msg := err.Error(); !strings.Contains(msg, tc.key+": option removed 2026-12-16") || !strings.Contains(msg, "remove it from the config") {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	for _, body := range []string{strings.Replace(ai, "%s", "", 1), "kube_state: {kubeconfig: /k}\n"} {
		if _, err := loadYAML(t, labBase+body); err != nil {
			t.Errorf("without the removed keys: %v", err)
		}
	}
	// a key of the same name elsewhere is not the removed option
	if _, err := loadYAML(t, labBase+"safety_policy: {version: remedy.policy/v1, accuracy_gate: {min_samples: 5}}\n"); err != nil {
		t.Errorf("min_samples: %v", err)
	}
}
