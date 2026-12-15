package ai

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// A bad_deployment reconciled to config_drift gets no resync when a stray object names the drifted workload.
func TestReconcileDriftStray(t *testing.T) {
	s := contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "geo",
		Labels: map[string]string{"remedy_k8s_drift": "1", labelDriftObjects: "Deployment/geo", "remedy_k8s_stray_drives": "CronJob/x>Deployment/geo"}}}
	d := contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "bad_deployment", Layer: contract.L3Code}}
	if !ReconcileDrift(&d, s) || d.Fix != nil || !d.ReportOnly || d.Conclusion.Category != "config_drift" {
		t.Fatalf("%+v %+v", d.Conclusion, d)
	}
	s.Target.Labels["remedy_k8s_stray_drives"] = "CronJob/x>Deployment/other"
	d = contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "bad_deployment", Layer: contract.L3Code}}
	if !ReconcileDrift(&d, s) || d.Fix == nil || d.Fix.Op != "resync" || d.ReportOnly {
		t.Fatalf("other object: %+v", d)
	}
}

// revert_only_cause's "only a condition" case says so in the reason (not "no plugin changes it"); at a place where
// the references are not the cause (scheduling) the commit is reverted.
func TestApplyAxesRevertOnlyCondition(t *testing.T) {
	sym := func(paths string) contract.Symptom {
		return contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Name: "worker", Labels: map[string]string{
			contract.LabelChange: "rollout", contract.LabelChangeGitops: "1", contract.LabelRepoCommitPaths: paths,
			"remedy_change_config_refs": "?", "remedy_repo_config_refs": "Secret/postgres-app:repo"}}}
	}
	d := &Diagnoser{Fixes: axisrules.Fixes{Origin: true, RevertOnlyCause: true}}
	cfg := &contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "runtime_config_value", Where: "runtime_config", Origin: "gitops_change", Layer: contract.L1Config}}
	d.applyAxes(cfg, sym("containers[worker].env[X]"))
	if !cfg.ReportOnly || cfg.Fix != nil || !strings.Contains(cfg.Reason, i18n.T("ai.revert-only-condition", "runtime_config")) || strings.Contains(cfg.Reason, i18n.T("ai.axis-report", "runtime_config")) {
		t.Errorf("config place: %v %+v %q", cfg.ReportOnly, cfg.Fix, cfg.Reason)
	}
	sch := &contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "scheduling_failure", Where: "scheduling", Origin: "gitops_change", Layer: contract.L1Config}}
	d.applyAxes(sch, sym("schedulingGates,strategy"))
	if sch.ReportOnly || sch.Fix == nil || sch.Fix.Op != "revert-change" {
		t.Errorf("scheduling: %v %+v %q", sch.ReportOnly, sch.Fix, sch.Reason)
	}
}

// revert_only_cause's case (a), the revert would undo more than the cause (an unrelated sidecar in the same commit):
// its own reason — the plugin could revert, but that goes beyond the cause — never "no plugin changes it", in every
// language.
func TestApplyAxesRevertBeyondCause(t *testing.T) {
	s := contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Name: "worker", Labels: map[string]string{
		contract.LabelChange: "rollout", contract.LabelChangeGitops: "1",
		contract.LabelRepoCommitPaths: "containers[debug],containers[worker].env[TX_TIMEOUT],shareProcessNamespace"}}}
	d := &Diagnoser{Fixes: axisrules.Fixes{Origin: true, RevertOnlyCause: true}}
	for _, l := range i18n.Langs {
		restore := i18n.Use(l)
		cfg := &contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "runtime_config_value", Where: "runtime_config", Origin: "gitops_change", Layer: contract.L1Config}}
		d.applyAxes(cfg, s)
		if !cfg.ReportOnly || cfg.Fix != nil || !strings.Contains(cfg.Reason, i18n.T("ai.revert-beyond-cause", "runtime_config")) ||
			strings.Contains(cfg.Reason, i18n.T("ai.axis-report", "runtime_config")) || strings.Contains(cfg.Reason, i18n.T("ai.revert-only-condition", "runtime_config")) {
			t.Errorf("%s: %v %+v %q", l, cfg.ReportOnly, cfg.Fix, cfg.Reason)
		}
		restore()
	}
}
