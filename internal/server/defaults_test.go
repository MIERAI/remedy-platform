package server

import "testing"

// The 2026-12-17 product defaults (defaults.go): each switch is on where its facts are configured, off (no error)
// where they are not, and the value as written wins.
func TestProductDefaults(t *testing.T) {
	const (
		ks = "kube_state: {kubeconfig: /k}\n"
		ws = "workload_spec: true\n"
		rc = "recent_change: {source: prometheus}\n"
	)
	for _, tc := range []struct {
		name, body                string
		onlyCause, recent, rcause bool
	}{
		{"nothing configured", "", false, false, false},
		{"kube_state only", ks, false, false, false},
		{"recent_change only", rc, false, false, false},
		{"workload_spec only", ws, true, false, false},
		{"workload_spec + recent_change", ws + rc, true, true, false},
		{"workload_spec + kube_state", ws + ks, true, false, true},
		{"all facts", ws + ks + rc, true, true, true},
		{"all facts, all written false", ws + ks + rc +
			"action_policy: {revert_only_cause: false, revert_recent_commit: false}\nverify: {revert_cause: false}\n", false, false, false},
		{"written true", ws + ks + rc + "action_policy: {revert_only_cause: true, revert_recent_commit: true}\nverify: {revert_cause: true}\n", true, true, true},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if c.ActionPolicy.RevertOnlyCause != tc.onlyCause || c.ActionPolicy.RevertRecentCommit != tc.recent || c.Verify.RevertCause != tc.rcause {
			t.Errorf("%s: revert_only_cause %v revert_recent_commit %v revert_cause %v, want %v %v %v", tc.name,
				c.ActionPolicy.RevertOnlyCause, c.ActionPolicy.RevertRecentCommit, c.Verify.RevertCause, tc.onlyCause, tc.recent, tc.rcause)
		}
		if len(c.unverifiedOn()) != 0 {
			t.Errorf("%s: unverified switches on: %v", tc.name, c.unverifiedOn())
		}
	}
}

// verify.cure (A6, 2026-12-17): on with no facts at all, written false wins, written true stays on; never an
// unverified switch.
func TestCureDefault(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{"", true},
		{"verify: {cure: false}\n", false},
		{"verify: {cure: true}\n", true},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if err != nil {
			t.Fatalf("%q: %v", tc.body, err)
		}
		if c.Verify.Cure != tc.want {
			t.Errorf("%q: cure %v, want %v", tc.body, c.Verify.Cure, tc.want)
		}
		if len(c.unverifiedOn()) != 0 {
			t.Errorf("%q: unverified switches on: %v", tc.body, c.unverifiedOn())
		}
	}
}
