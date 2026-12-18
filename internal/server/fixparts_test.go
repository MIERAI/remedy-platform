package server

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
)

// The former fixes_2026_12_14 parts are always on; the section is refused with a pointer to the new name;
// action_policy.revert_only_cause is on by default with the workload spec (defaults.go), off without it, false turns
// it off, and written true needs the workload spec; baseline markers need the workload spec.
func TestFixPartsConfig(t *testing.T) {
	on := axisrules.Fixes{Origin: true, StrayOverDrift: true, DriftMemory: true}
	only := on
	only.RevertOnlyCause = true
	upstream := on
	upstream.RevertUpstream = true
	const ks = "kube_state: {kubeconfig: k}\n"
	for _, tc := range []struct {
		name, body, err string
		want            axisrules.Fixes
		drift           bool
		markers         int
	}{
		{"default", "", "", on, false, 0},
		{"drift parts with kube_state and workload_spec", "workload_spec: true\n" + ks, "", only, true, 0},
		{"revert_only_cause written false", "workload_spec: true\naction_policy: {revert_only_cause: false}\n", "", on, false, 0},
		{"safety_policy revert_only_cause false", "workload_spec: true\nsafety_policy: {version: remedy.policy/v1, revert_only_cause: false}\n", "", on, false, 0},
		{"revert_only_cause written in both places", "workload_spec: true\naction_policy: {revert_only_cause: false}\nsafety_policy: {version: remedy.policy/v1, revert_only_cause: false}\n", "same setting", on, false, 0},
		{"no drift parts without workload_spec", ks, "", on, false, 0},
		{"fixes_2026_12_14 removed", "fixes_2026_12_14: {origin: true}\n", "fixes_2026_12_14: option removed", on, false, 0},
		{"fixes_2026_12_14 points to the new name", "workload_spec: true\nfixes_2026_12_14: {revert_only_cause: true}\n", "action_policy.revert_only_cause", on, false, 0},
		{"revert_only_cause", "workload_spec: true\naction_policy: {revert_only_cause: true}\n", "", only, false, 0},
		{"revert_only_cause without workload_spec", "action_policy: {revert_only_cause: true}\n", "revert_only_cause needs workload_spec", on, false, 0},
		{"revert_upstream", "action_policy: {revert_upstream: true}\n", "", upstream, false, 0},
		{"markers without workload_spec", "recent_change: {source: prometheus, baseline_markers: ['B: {namespace}']}\n", "needs workload_spec", on, false, 0},
		{"markers", "workload_spec: true\nrecent_change: {source: prometheus, baseline_markers: ['B: {namespace}']}\n", "", only, false, 1},
		{"empty marker", "workload_spec: true\nrecent_change: {source: prometheus, baseline_markers: [' ']}\n", "one-line", on, false, 0},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
			continue
		}
		if err != nil {
			continue
		}
		if c.FixesOf() != tc.want || c.driftParts() != tc.drift {
			t.Errorf("%s: %+v drift %v", tc.name, c.FixesOf(), c.driftParts())
		}
		if c.RecentChange != nil && len(c.RecentChange.BaselineMarkers) != tc.markers || c.RecentChange == nil && tc.markers != 0 {
			t.Errorf("%s: markers %+v", tc.name, c.RecentChange)
		}
	}
}
