package ai

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

func TestApplyAxes(t *testing.T) {
	rollout := contract.Symptom{Target: contract.Target{Name: "worker", Labels: map[string]string{contract.LabelChange: "restart"}}}
	none := contract.Symptom{Target: contract.Target{Name: "worker"}}
	tpl := &contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "256Mi"}}
	diag := func(cat, w, o string, l contract.Layer, fix *contract.FixSpec) *contract.Diagnosis {
		return &contract.Diagnosis{Conclusion: &contract.Conclusion{Category: cat, Layer: l, Where: w, Origin: o}, Fix: fix}
	}

	// a cause a human fixes: report-only, never an L0 "no fix"
	d := diag("dependency_failure", "", "", contract.L0NoFix, nil)
	(&Diagnoser{}).applyAxes(d, none)
	if !d.ReportOnly || d.Fix != nil || d.Conclusion.Where != "dependency" || d.Conclusion.Origin != "unknown" {
		t.Errorf("dependency: %+v %+v", d, d.Conclusion)
	}
	// a runtime configuration value rolled out through the repository: revert-change, layer L1
	d = diag("db_latency", "runtime_config", "gitops_change", contract.L0NoFix, nil)
	(&Diagnoser{}).applyAxes(d, rollout)
	if d.Fix == nil || d.Fix.Op != decide.OpRevertChange || d.Conclusion.Layer != contract.L1Config || d.ReportOnly {
		t.Errorf("revert: %+v %+v", d.Fix, d.Conclusion)
	}
	// the same without a rollout record: origin unknown, nothing to revert, said in the reason
	d = diag("runtime_config_value", "runtime_config", "gitops_change", contract.L1Config, nil)
	(&Diagnoser{}).applyAxes(d, none)
	if d.Fix != nil || d.Conclusion.Origin != "unknown" || !strings.Contains(d.Reason, "gitops_change") {
		t.Errorf("unsupported origin: %+v %q", d.Conclusion, d.Reason)
	}
	// the repository shows the change: the platform's origin overrides the model's out_of_band → revert-change
	repoYes := contract.Symptom{Target: contract.Target{Name: "worker", Labels: map[string]string{contract.LabelChange: "restart", contract.LabelChangeGitops: "1"}}}
	d = diag("crash_loop_bad_config", "startup_config", "out_of_band", contract.L1Config, nil)
	(&Diagnoser{}).applyAxes(d, repoYes)
	if d.Fix == nil || d.Fix.Op != decide.OpRevertChange || d.Conclusion.Origin != "gitops_change" || !strings.Contains(d.Reason, "out_of_band") {
		t.Errorf("origin from the repository: %+v %+v %q", d.Fix, d.Conclusion, d.Reason)
	}
	// the repository was looked at and shows no change behind the rollout: the model cannot raise it to gitops_change
	repoNo := contract.Symptom{Target: contract.Target{Name: "worker", Labels: map[string]string{contract.LabelChange: "restart", contract.LabelChangeGitops: "0"}}}
	d = diag("runtime_config_value", "runtime_config", "gitops_change", contract.L1Config, nil)
	(&Diagnoser{}).applyAxes(d, repoNo)
	if d.Fix != nil || d.Conclusion.Origin != "unknown" {
		t.Errorf("repository says no: %+v %+v", d.Fix, d.Conclusion)
	}
	// model-filled template: kept by default, a suggestion in suggest mode
	d = diag("resource_limit_misconfiguration", "resources", "no_change", contract.L1Config, tpl)
	(&Diagnoser{}).applyAxes(d, none)
	if d.Fix != tpl {
		t.Errorf("template pr: %+v", d.Fix)
	}
	d = diag("resource_limit_misconfiguration", "resources", "no_change", contract.L1Config, tpl)
	(&Diagnoser{TemplateFixes: axisrules.TemplateSuggest}).applyAxes(d, none)
	if d.Fix != nil || d.ReportOnly || !strings.Contains(d.Reason, "limits.memory=256Mi") {
		t.Errorf("template suggest: %+v %q", d.Fix, d.Reason)
	}
	// a template proposed for a repository change stands; in suggest mode the revert replaces it, the values are suggested
	d = diag("resource_limit_misconfiguration", "resources", "gitops_change", contract.L1Config, tpl)
	(&Diagnoser{}).applyAxes(d, rollout)
	if d.Fix != tpl {
		t.Errorf("template over revert: %+v", d.Fix)
	}
	d = diag("resource_limit_misconfiguration", "resources", "gitops_change", contract.L1Config, tpl)
	(&Diagnoser{TemplateFixes: axisrules.TemplateSuggest}).applyAxes(d, rollout)
	if d.Fix == nil || d.Fix.Op != decide.OpRevertChange || !strings.Contains(d.Reason, "limits.memory=256Mi") {
		t.Errorf("suggest + revert: %+v %q", d.Fix, d.Reason)
	}
	// not a fault stays L0 no-fix
	d = diag("recovered", "", "", contract.L0NoFix, nil)
	(&Diagnoser{}).applyAxes(d, none)
	if d.ReportOnly || d.Fix != nil || d.Conclusion.Where != "not_a_fault" {
		t.Errorf("not a fault: %+v", d)
	}
}

// The conclusion keeps the model's own origin and says where the final one comes from, so the two can be scored apart.
func TestApplyAxesRecordsOriginSource(t *testing.T) {
	label := func(kv ...string) contract.Symptom {
		l := map[string]string{contract.LabelChange: "restart"}
		for i := 0; i+1 < len(kv); i += 2 {
			l[kv[i]] = kv[i+1]
		}
		return contract.Symptom{Target: contract.Target{Name: "worker", Labels: l}}
	}
	for _, c := range []struct {
		name, cat, w, o string
		s               contract.Symptom
		origin, source  string
		reason          string
	}{
		{"repo overrides", "crash_loop_bad_config", "runtime_config", "out_of_band",
			label(contract.LabelChangeGitops, "1", contract.LabelRepoCommitPaths, "containers[worker].env[X]"), "gitops_change", "repo", "out_of_band"},
		{"the commit cannot be the cause", "db_latency", "db_internal", "out_of_band",
			label(contract.LabelChangeGitops, "1", contract.LabelRepoCommitPaths, "containers[worker].env[X]"), "out_of_band", "model", ""},
		{"drift outranks the repository", "crash_loop_bad_config", "image", "gitops_change",
			label(contract.LabelChangeGitops, "1", "remedy_k8s_drift", "1", "remedy_k8s_drift_objects", "Deployment/worker"), "out_of_band", "drift", "gitops_change"},
		{"unverified", "crash_loop_bad_config", "runtime_config", "out_of_band", label(), "out_of_band", "model", "未验证"},
		{"unsupported", "resource_limit_misconfiguration", "resources", "gitops_change", label(contract.LabelChangeGitops, "0"), "unknown", "facts", "gitops_change"},
	} {
		d := &contract.Diagnosis{Conclusion: &contract.Conclusion{Category: c.cat, Layer: contract.L1Config, Where: c.w, Origin: c.o}}
		(&Diagnoser{}).applyAxes(d, c.s)
		k := d.Conclusion
		if k.Origin != c.origin || k.OriginSource != c.source || k.OriginModel != c.o || !strings.Contains(d.Reason, c.reason) {
			t.Errorf("%s: %+v reason %q", c.name, k, d.Reason)
		}
	}
}
