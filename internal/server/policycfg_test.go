package server

import (
	"reflect"
	"strings"
	"testing"
)

// The old keys and the safety_policy section are the same settings: each pair loads to the same fields the platform
// reads and prints the same effective policy.
func TestSafetyPolicyMapsOldKeys(t *testing.T) {
	for _, tc := range []struct{ name, old, new string }{
		{"allow", "action_policy:\n  allow: {min_confidence: 0.8, needs_human: true, rules: [{where: runtime_config, actions: []}], mitigations: [gitops/rollback]}\n",
			"safety_policy:\n  version: remedy.policy/v1\n  allow: {min_confidence: 0.8, needs_human: true, rules: [{where: runtime_config, actions: []}], mitigations: [gitops/rollback]}\n"},
		{"repeat+intensity", "restart_limit:\n  repeat: {limit: 2, window: 30m, actions: {gitops/resync: {limit: 1, window: 2h}}}\n  intensity: {limit: 3, window: 30m, backoff: 10m}\n",
			"safety_policy:\n  version: remedy.policy/v1\n  repeat: {limit: 2, window: 30m, actions: {gitops/resync: {limit: 1, window: 2h}}}\n  intensity: {limit: 3, window: 30m, backoff: 10m}\n"},
		{"prs", "limits: {prs_per_repo_per_day: 5}\n", "safety_policy: {version: remedy.policy/v1, prs_per_repo_per_day: 5}\n"},
		{"op_precision", "gate: {op_precision: {window: 10, min_samples: 3, threshold: 0.6}}\n",
			"safety_policy: {version: remedy.policy/v1, op_precision: {window: 10, min_samples: 3, threshold: 0.6}}\n"},
		{"tier", "lab: true\ndata_class: synthetic\naction_policy: {tier: lab}\n", "lab: true\ndata_class: synthetic\nsafety_policy: {version: remedy.policy/v1, tier: lab}\n"},
	} {
		co, err := loadYAML(t, labBase+tc.old)
		if err != nil {
			t.Fatalf("%s old: %v", tc.name, err)
		}
		cn, err := loadYAML(t, labBase+tc.new)
		if err != nil {
			t.Fatalf("%s new: %v", tc.name, err)
		}
		if !reflect.DeepEqual(co.AllowPolicy(), cn.AllowPolicy()) || !reflect.DeepEqual(co.repeatLimit(), cn.repeatLimit()) ||
			co.Limits != cn.Limits || !reflect.DeepEqual(co.Gate.OpPrecision, cn.Gate.OpPrecision) || co.PolicyTier() != cn.PolicyTier() {
			t.Errorf("%s: mapped fields differ", tc.name)
		}
		io, _ := co.intensity()
		in, _ := cn.intensity()
		if io.Limit != in.Limit || io.Window != in.Window || io.Backoff != in.Backoff {
			t.Errorf("%s: intensity %+v vs %+v", tc.name, io, in)
		}
		po, _, _ := co.EffectivePolicy()
		pn, _, _ := cn.EffectivePolicy()
		if po != pn {
			t.Errorf("%s: effective policy differs:\n%s\n---\n%s", tc.name, po, pn)
		}
	}
	co, _ := loadYAML(t, labBase+"action_policy: {revert_only_cause: true}\nworkload_spec: true\n")
	cn, err := loadYAML(t, labBase+"safety_policy: {version: remedy.policy/v1, revert_only_cause: true}\nworkload_spec: true\n")
	if err != nil || co.FixesOf() != cn.FixesOf() || !cn.FixesOf().RevertOnlyCause {
		t.Fatalf("revert_only_cause: %v", err)
	}
}

// No section = today's defaults; the items without an old key reach the gate and the loop.
func TestSafetyPolicyDefaultsAndNewItems(t *testing.T) {
	c, err := loadYAML(t, labBase)
	if err != nil {
		t.Fatal(err)
	}
	text, digest, err := c.EffectivePolicy()
	if err != nil || len(digest) != 16 {
		t.Fatal(err, digest)
	}
	for _, want := range []string{"version: remedy.policy/v1", "tier: default", "allow: null", "repeat: null", "max_attempts: 2",
		"max_mitigations: 1", "prs_per_repo_per_day: 3", "window: 30", "min_samples: 20", "threshold: 0.9", "never merges"} {
		if !strings.Contains(text, want) {
			t.Errorf("defaults: no %q in\n%s", want, text)
		}
	}
	if c.maxAttempts() != 0 || c.accuracyGate() != (AccuracyGateConfig{}) {
		t.Fatal("no section must leave the gate and the loop at their own defaults")
	}
	c, err = loadYAML(t, labBase+"safety_policy: {version: remedy.policy/v1, max_attempts: 3, accuracy_gate: {min_samples: 40, threshold: 0.95}}\n")
	if err != nil || c.maxAttempts() != 3 || c.accuracyGate() != (AccuracyGateConfig{MinSamples: 40, Threshold: 0.95}) {
		t.Fatalf("new items: %v %d %+v", err, c.maxAttempts(), c.accuracyGate())
	}
}

// Refused at load: a missing or other version, an item in two places, values that would switch a rule off or make no
// sense, and the old keys' own checks on mapped values (an unknown op, tier lab without a lab).
func TestSafetyPolicyRefusals(t *testing.T) {
	v := "safety_policy:\n  version: remedy.policy/v1\n"
	for _, tc := range []struct{ body, err string }{
		{"safety_policy: {max_attempts: 2}\n", "safety_policy.version"},
		{"safety_policy: {version: remedy.policy/v2}\n", "safety_policy.version"},
		{v + "  allow: {default: [fix]}\naction_policy: {allow: {default: [fix]}}\n", "set it in one place"},
		{v + "  tier: default\naction_policy: {tier: default}\n", "set it in one place"},
		{v + "  revert_only_cause: false\naction_policy: {revert_only_cause: true}\nworkload_spec: true\n", "set it in one place"},
		{v + "  repeat: {limit: 2, window: 30m}\nrestart_limit: {repeat: {limit: 2, window: 30m}}\n", "set it in one place"},
		{v + "  intensity: {limit: 3, window: 30m, backoff: 10m}\nrestart_limit: {intensity: {limit: 3, window: 30m, backoff: 10m}}\n", "set it in one place"},
		{v + "  prs_per_repo_per_day: 2\nlimits: {prs_per_repo_per_day: 2}\n", "set it in one place"},
		{v + "  op_precision: {window: 10}\ngate: {op_precision: {window: 10}}\n", "set it in one place"},
		{v + "  max_attempts: 0\n", "max_attempts 0"},
		{v + "  prs_per_repo_per_day: 0\n", "prs_per_repo_per_day 0"},
		{v + "  accuracy_gate: {threshold: 1.5}\n", "accuracy_gate"},
		{v + "  allow: {default: [gitops/no-such-op]}\n", "not an op of a fixer plugin"},
		{v + "  tier: lab\n", "tier lab"},
		{v + "  repeat: {limit: 0, window: 30m}\n", "restart_limit.repeat"},
		{v + "  needs_human_fields: {gitops/no-such-op: [x]}\n", "needs_human_fields"},
		{v + "  mitigation_only_ops: [nope/x]\n", "mitigation_only_ops"},
	} {
		_, err := loadYAML(t, labBase+tc.body)
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q: err = %v, want %q", tc.body, err, tc.err)
		}
	}
}

// The op table can only grow: additions join policy.DefaultOps, the defaults stay.
func TestSafetyPolicyOpsAddOnly(t *testing.T) {
	c, err := loadYAML(t, labBase+"safety_policy: {version: remedy.policy/v1, needs_human_fields: {gitops/set-replicas: [value]}, mitigation_only_ops: [gitops/set-replicas]}\n")
	if err != nil {
		t.Fatal(err)
	}
	ops := c.policyOps()
	if !reflect.DeepEqual(ops.NeedsHuman["api-factory/append-example"], []string{"结果"}) || !reflect.DeepEqual(ops.NeedsHuman["gitops/set-replicas"], []string{"value"}) ||
		!reflect.DeepEqual(ops.MitigationOnly, []string{"gitops/rollback", "gitops/scale-out", "gitops/set-replicas"}) {
		t.Fatalf("%+v", ops)
	}
	if c, _ := loadYAML(t, labBase); c.policyOps() != nil {
		t.Fatal("no additions: the defaults (nil)")
	}
}

// kube_state's reads outside the namespace (kubectl get -A) follow the data class: on with synthetic data, off with
// personal / production data unless the policy opts in; the effective policy says which.
func TestClusterWideReadsByDataClass(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{"data_class: synthetic\n", true},
		{"", false}, // production by default
		{"data_class: production\n", false},
		{"data_class: personal\n", false},
		{"data_class: production\nsafety_policy: {version: remedy.policy/v1, cluster_wide_reads: true}\n", true},
		{"data_class: synthetic\nsafety_policy: {version: remedy.policy/v1, cluster_wide_reads: false}\n", false},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if err != nil {
			t.Fatal(err)
		}
		text, _, _ := c.EffectivePolicy()
		if c.clusterWideReads() != tc.want || !strings.Contains(text, "cluster_wide_reads: "+map[bool]string{true: "true", false: "false"}[tc.want]) {
			t.Errorf("%q: %v, want %v", tc.body, c.clusterWideReads(), tc.want)
		}
	}
}
