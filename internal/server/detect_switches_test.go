package server

import (
	"strings"
	"testing"
)

// fixes_2026_12_14.stray_cluster / upstream_facts / resync_cause: off unless set; each needs what it reads.
func TestDetectSwitchesConfig(t *testing.T) {
	const ks = "kube_state: {kubeconfig: /k}\n"
	const rc = "recent_change: {source: prometheus}\n"
	const ws = "workload_spec: true\n"
	for _, tc := range []struct {
		name, body, err      string
		cluster, up, resyncC bool
	}{
		{"off", ks + rc, "", false, false, false},
		{"stray_cluster", ks + "fixes_2026_12_14: {stray_cluster: true}\n", "", true, false, false},
		{"stray_cluster without kube_state", "fixes_2026_12_14: {stray_cluster: true}\n", "needs kube_state", false, false, false},
		{"upstream_facts without workload_spec", rc + "fixes_2026_12_14: {upstream_facts: true}\n", "needs recent_change and workload_spec", false, false, false},
		{"upstream_facts without recent_change", ws + "fixes_2026_12_14: {upstream_facts: true}\n", "needs recent_change and workload_spec", false, false, false},
		{"upstream_facts", ws + rc + "fixes_2026_12_14: {upstream_facts: true}\n", "", false, true, false},
		{"resync_cause without kube_state", ws + "fixes_2026_12_14: {resync_cause: true}\n", "needs kube_state", false, false, false},
		{"resync_cause without workload_spec", ks + "fixes_2026_12_14: {resync_cause: true}\n", "needs kube_state", false, false, false},
		{"resync_cause", ws + ks + "fixes_2026_12_14: {resync_cause: true}\n", "", false, false, true},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
			continue
		}
		if err != nil {
			continue
		}
		x := c.fixes()
		if x.StrayCluster != tc.cluster || x.UpstreamFacts != tc.up || x.ResyncCause != tc.resyncC {
			t.Errorf("%s: %+v", tc.name, x)
		}
		if c.FixesOf().Any() {
			t.Errorf("%s: decide switches on: %+v", tc.name, c.FixesOf())
		}
	}
}
