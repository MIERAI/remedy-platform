package ai

import (
	"reflect"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

// action_policy.allow and recent_change.config_refs as the AI path sees them. Off (no allow-list, no config-refs
// label): the same diagnosis as before, reason included.
func TestApplyAxesAllowAndConfigRefs(t *testing.T) {
	repoYes := func(extra map[string]string) contract.Symptom {
		l := map[string]string{contract.LabelChange: "restart", contract.LabelChangeGitops: "1", contract.LabelRepoCommitPaths: "containers[worker].envFrom"}
		for k, v := range extra {
			l[k] = v
		}
		return contract.Symptom{Target: contract.Target{Name: "worker", Labels: l}}
	}
	diag := func(c float64) *contract.Diagnosis {
		return &contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "runtime_config_value", Layer: contract.L1Config,
			Where: "runtime_config", Origin: "gitops_change", Confidence: c}}
	}

	// off: revert-change, as before; a nil allow-list and an absent label are the same diagnosis byte for byte
	a, b := diag(0.5), diag(0.5)
	(&Diagnoser{}).applyAxes(a, repoYes(nil))
	(&Diagnoser{Allow: nil}).applyAxes(b, repoYes(nil))
	if a.Fix == nil || a.Fix.Op != decide.OpRevertChange || a.ReportOnly || !reflect.DeepEqual(a, b) {
		t.Fatalf("off: %+v %q", a.Fix, a.Reason)
	}

	// allow-list: runtime_config is report-only
	d := diag(0.95)
	(&Diagnoser{Allow: &decide.AllowPolicy{Rules: []decide.AllowRule{{Where: "runtime_config"}}}}).applyAxes(d, repoYes(nil))
	if d.Fix != nil || !d.ReportOnly || !strings.Contains(d.Reason, "action_policy.allow") || d.Conclusion.Origin != "gitops_change" {
		t.Errorf("allow-list: %+v %q", d.Fix, d.Reason)
	}
	// allow-list: confidence threshold
	d = diag(0.5)
	(&Diagnoser{Allow: &decide.AllowPolicy{MinConfidence: 0.8}}).applyAxes(d, repoYes(nil))
	if d.Fix != nil || !d.ReportOnly || !strings.Contains(d.Reason, "0.50") {
		t.Errorf("confidence: %+v %q", d.Fix, d.Reason)
	}
	d = diag(0.9)
	(&Diagnoser{Allow: &decide.AllowPolicy{MinConfidence: 0.8}}).applyAxes(d, repoYes(nil))
	if d.Fix == nil || d.ReportOnly {
		t.Errorf("confidence above: %+v %q", d.Fix, d.Reason)
	}

	// config refs written after the commit: origin unknown, no revert, the reason says why
	d = diag(0.9)
	(&Diagnoser{}).applyAxes(d, repoYes(map[string]string{"remedy_change_config_refs": "1"}))
	if d.Fix != nil || d.Conclusion.Origin != "unknown" || d.Conclusion.OriginSource != axisrules.SourceFacts || !strings.Contains(d.Reason, "ConfigMap / Secret") {
		t.Errorf("config refs: %+v %+v %q", d.Fix, d.Conclusion, d.Reason)
	}
	// checked and clean: gitops_change from the repository as before
	d = diag(0.9)
	(&Diagnoser{}).applyAxes(d, repoYes(map[string]string{"remedy_change_config_refs": "0"}))
	if d.Fix == nil || d.Conclusion.Origin != "gitops_change" {
		t.Errorf("config refs clean: %+v %+v", d.Fix, d.Conclusion)
	}
}
