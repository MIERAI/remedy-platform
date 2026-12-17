package ai

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// The reason names why the origin stands or not: gitops_change kept because an upstream workload's commit and rollout
// back it is not "not supported, taken as unknown"; a gitops_change nothing backs still is.
func TestOriginNoteUpstreamKept(t *testing.T) {
	diag := func() *contract.Diagnosis {
		return &contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "scheduling_failure", Layer: contract.L1Config,
			Where: "scheduling", Origin: "gitops_change", Confidence: 0.9}}
	}
	upstream := contract.Symptom{Target: contract.Target{Name: "web", Labels: map[string]string{contract.LabelChange: "none",
		contract.LabelChangeGitops: "0", "remedy_change_upstream": "postgres", "remedy_change_upstream_paths": "nodeName"}}}
	d := diag()
	dx := &Diagnoser{Fixes: axisrules.Fixes{Origin: true, StrayOverDrift: true, DriftMemory: true}} // as the server sets them
	dx.applyAxes(d, upstream)
	kept, unsupported := i18n.T("ai.origin-upstream-kept", "gitops_change"), i18n.T("ai.origin-unsupported", "gitops_change")
	if d.Conclusion.Origin != "gitops_change" || !strings.Contains(d.Reason, kept) || strings.Contains(d.Reason, unsupported) {
		t.Fatalf("upstream: origin %s reason %q", d.Conclusion.Origin, d.Reason)
	}
	if d.Fix != nil {
		t.Errorf("upstream: the alerting workload reverted: %+v", d.Fix)
	}
	// nothing backs it: no rollout, no upstream commit → unknown, the unsupported note as before
	none := contract.Symptom{Target: contract.Target{Name: "web", Labels: map[string]string{contract.LabelChange: "none", contract.LabelChangeGitops: "0",
		"remedy_change_upstream": "none"}}}
	d = diag()
	dx.applyAxes(d, none)
	if d.Conclusion.Origin != "unknown" || !strings.Contains(d.Reason, unsupported) || strings.Contains(d.Reason, kept) {
		t.Fatalf("unsupported: origin %s reason %q", d.Conclusion.Origin, d.Reason)
	}
}
