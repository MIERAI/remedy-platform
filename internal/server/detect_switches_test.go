package server

import (
	"strings"
	"testing"
)

// kube_state.cluster_wide, recent_change.upstream and verify.resync_cause: off unless set; upstream needs workload_spec,
// resync_cause needs kube_state and workload_spec.
func TestDetectSwitchesConfig(t *testing.T) {
	const ks = "kube_state: {kubeconfig: /k%s}\n"
	const rc = "recent_change: {source: prometheus%s}\n"
	for _, tc := range []struct {
		name, body, err      string
		cluster, up, resyncC bool
	}{
		{"off", strings.Replace(ks, "%s", "", 1) + strings.Replace(rc, "%s", "", 1), "", false, false, false},
		{"cluster_wide", strings.Replace(ks, "%s", ", cluster_wide: true", 1), "", true, false, false},
		{"upstream without workload_spec", strings.Replace(rc, "%s", ", upstream: true", 1), "needs workload_spec", false, false, false},
		{"upstream", "workload_spec: true\n" + strings.Replace(rc, "%s", ", upstream: true", 1), "", false, true, false},
		{"resync_cause without kube_state", "workload_spec: true\nverify: {resync_cause: true}\n", "needs kube_state", false, false, false},
		{"resync_cause without workload_spec", strings.Replace(ks, "%s", "", 1) + "verify: {resync_cause: true}\n", "needs kube_state", false, false, false},
		{"resync_cause", "workload_spec: true\n" + strings.Replace(ks, "%s", "", 1) + "verify: {resync_cause: true}\n", "", false, false, true},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
			continue
		}
		if err != nil {
			continue
		}
		if got := c.KubeState != nil && c.KubeState.ClusterWide; got != tc.cluster {
			t.Errorf("%s: cluster_wide %v", tc.name, got)
		}
		if got := c.RecentChange != nil && c.RecentChange.Upstream; got != tc.up {
			t.Errorf("%s: upstream %v", tc.name, got)
		}
		if c.Verify.ResyncCause != tc.resyncC {
			t.Errorf("%s: resync_cause %v", tc.name, c.Verify.ResyncCause)
		}
	}
}
