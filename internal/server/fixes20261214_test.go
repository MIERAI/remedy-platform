package server

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
)

// fixes_2026_12_14 and recent_change.baseline_markers: off unless set; the drift switches need the drift check, the
// markers the workload spec.
func TestFixes20261214Config(t *testing.T) {
	const ks = "workload_spec: true\nkube_state: {kubeconfig: k}\n"
	for _, tc := range []struct {
		name, body, err string
		want            axisrules.Fixes
		markers         int
	}{
		{"off", "", "", axisrules.Fixes{}, 0},
		{"origin", "fixes_2026_12_14: {origin: true}\n", "", axisrules.Fixes{Origin: true}, 0},
		{"stray without kube_state", "fixes_2026_12_14: {stray_over_drift: true}\n", "need kube_state", axisrules.Fixes{}, 0},
		{"drift_memory", ks + "fixes_2026_12_14: {drift_memory: true, stray_over_drift: true}\n", "", axisrules.Fixes{DriftMemory: true, StrayOverDrift: true}, 0},
		{"markers without workload_spec", "recent_change: {source: prometheus, baseline_markers: ['B: {namespace}']}\n", "needs workload_spec", axisrules.Fixes{}, 0},
		{"markers", "workload_spec: true\nrecent_change: {source: prometheus, baseline_markers: ['B: {namespace}']}\n", "", axisrules.Fixes{}, 1},
		{"empty marker", "workload_spec: true\nrecent_change: {source: prometheus, baseline_markers: [' ']}\n", "one-line", axisrules.Fixes{}, 0},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
			continue
		}
		if err != nil {
			continue
		}
		if c.FixesOf() != tc.want {
			t.Errorf("%s: %+v", tc.name, c.FixesOf())
		}
		if c.RecentChange != nil && len(c.RecentChange.BaselineMarkers) != tc.markers || c.RecentChange == nil && tc.markers != 0 {
			t.Errorf("%s: markers %+v", tc.name, c.RecentChange)
		}
	}
}
