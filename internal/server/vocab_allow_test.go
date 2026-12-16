package server

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/policy"
)

// vocab: off unless set; v0.2 / v0.3 / v0.4 reach the diagnoser and the rule engine; anything else is refused.
func TestVocabConfig(t *testing.T) {
	for _, tc := range []struct {
		body string
		want decide.Vocab
		err  string
	}{
		{"", decide.VocabV1, ""},
		{"vocab: v1\n", decide.VocabV1, ""},
		{"vocab: v0.2\n", decide.VocabV02, ""},
		{"vocab: v0.3\n", decide.VocabV03, ""},
		{"vocab: v0.4\n", decide.VocabV04, ""},
		{"vocab: v0.5\n", "", "vocab"},
		{"vocab: v9\n", "", "vocab"},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%q: %v", tc.body, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q: %v", tc.body, err)
		}
		if c.VocabOf() != tc.want {
			t.Errorf("%q: %q", tc.body, c.VocabOf())
		}
	}
}

// action_policy.allow: ops of the fixer plugins (actions and mitigations), the wheres admission and node_component; unknown ops refused.
func TestAllowOpsConfig(t *testing.T) {
	for _, tc := range []struct{ body, err string }{
		{"action_policy: {allow: {rules: [{where: admission, actions: []}], default: [revert, gitops/resync], mitigations: []}}\n", ""},
		{"action_policy: {allow: {rules: [{where: node_component, actions: []}]}}\n", ""},
		{"action_policy: {allow: {default: [api-factory/add-rule, slo-platform/retire-slo, issue/open-issue, gitops/revert-change]}}\n", ""},
		{"action_policy: {allow: {default: [gitops/drop-table]}}\n", "not an op of a fixer plugin"},
		{"action_policy: {allow: {mitigations: [gitops/frobnicate]}}\n", "not an op of a fixer plugin"},
		{"action_policy: {allow: {mitigations: [rollback]}}\n", "<plugin>/<op>"},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: %v, want %q", tc.body, err, tc.err)
			continue
		}
		if err == nil && c.AllowPolicy() == nil {
			t.Errorf("%s: no policy", tc.body)
		}
	}
	c, err := loadYAML(t, labBase+"action_policy: {allow: {default: [revert], mitigations: []}}\n")
	if err != nil {
		t.Fatal(err)
	}
	if p := c.AllowPolicy(); p.Mitigations == nil {
		t.Error("mitigations: [] must be none, not unchecked")
	}
}

// the gate's allow-list: off changes nothing; on, a rule's own fix outside the list is dropped with the reason, a mitigation is
// made report-only with the reason.
func TestAllowFinalServer(t *testing.T) {
	mk := func() *contract.Diagnosis {
		return &contract.Diagnosis{By: "rule", Reason: "r",
			Conclusion: &contract.Conclusion{Category: "probe_misconfiguration", Where: "probe", Layer: contract.L1Config},
			Fix:        &contract.FixSpec{Plugin: "gitops", Op: "set-probe"},
			Mitigation: &contract.Mitigation{Fix: contract.FixSpec{Plugin: "gitops", Op: "rollback"}}}
	}
	d := mk()
	(&policy.Gate{}).Check(d, nil)
	if d.Fix == nil || d.ReportOnly || d.Reason != "r" || d.Mitigation.ReportOnly {
		t.Fatalf("off: %+v", d)
	}
	d = mk()
	(&policy.Gate{Allow: &decide.AllowPolicy{Default: []string{"revert", "gitops/resync"}, Mitigations: []string{}}}).Check(d, nil)
	if d.Fix != nil || !d.ReportOnly || !strings.Contains(d.Reason, "gitops/set-probe") || !strings.HasPrefix(d.Reason, "r; ") {
		t.Errorf("fix: %+v %q", d.Fix, d.Reason)
	}
	if !d.Mitigation.ReportOnly || !strings.Contains(d.Mitigation.Reason, "gitops/rollback") {
		t.Errorf("mitigation: %+v", d.Mitigation)
	}
}
