package diagnose

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
)

// TestRuleFixThroughTemplates: a rule's gitops fix for a template category is built by the fix template
// (values normalized, ranges checked); a value the template refuses leaves the conclusion without a fix.
func TestRuleFixThroughTemplates(t *testing.T) {
	set, err := rule.LoadDir("../../rules")
	if err != nil {
		t.Fatal(err)
	}
	diag := func(id string, edit func(map[string]string)) (string, string, string) {
		c, err := LoadCase("../../testdata/cases/" + id + ".json")
		if err != nil {
			t.Fatal(err)
		}
		if edit != nil {
			edit(c.Symptom.Target.Labels)
		}
		e := &Engine{Rules: set, Sources: casesrc.NewSources(c), Now: func() time.Time { return c.Symptom.StartsAt }}
		d, err := e.Diagnose(context.Background(), c.Symptom)
		if err != nil {
			t.Fatal(err)
		}
		if d.Fix == nil {
			return "", "", d.Reason
		}
		return d.Fix.Op, fmt.Sprintf("%v %v", d.Fix.Value, d.Fix.Fields), d.Reason
	}
	if op, v, _ := diag("traffic-spike-web-throttled", nil); op != "set-replicas" || !strings.HasPrefix(v, "8 ") {
		t.Fatalf("traffic spike: %s %s", op, v)
	}
	if op, v, _ := diag("probe-liveness-wrong-path", nil); op != "set-probe" ||
		v != "<nil> map[container:api failure_threshold:3 path:/healthz period_seconds:10 probe:liveness]" {
		t.Fatalf("probe: %s %s", op, v)
	}
	// a path the template refuses (from a manifest: untrusted) → no fix, the reason says why
	op, _, reason := diag("probe-liveness-wrong-path", func(l map[string]string) { l["remedy_probe_readiness_path"] = "/x y" })
	if op != "" || !strings.Contains(reason, "set-probe") {
		t.Fatalf("refused template: %q %q", op, reason)
	}
}

// TestManualRule: a rule with manual (no plugin makes the change) concludes without a fix; the reason carries the
// expanded human change.
func TestManualRule(t *testing.T) {
	set, err := rule.LoadDir("../../rules")
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		"k8s-quota-blocks-rollout":     "调大 namespace 的 ResourceQuota(或降低 api 的",
		"k8s-pending-pvc-missing":      "按调度器给的原因(pvc_missing)改",
		"k8s-service-selector-recent":  "把 Service catalog 的 selector",
		"k8s-traffic-spike-hpa-at-max": "调大 HPA front 的 maxReplicas(现在 1)",
	} {
		c, err := LoadCase("../../testdata/cases/" + id + ".json")
		if err != nil {
			t.Fatal(err)
		}
		e := &Engine{Rules: set, Sources: casesrc.NewSources(c), Now: func() time.Time { return c.Symptom.StartsAt }}
		d, err := e.Diagnose(context.Background(), c.Symptom)
		if err != nil {
			t.Fatal(err)
		}
		if d.Fix != nil || d.Conclusion == nil || d.Conclusion.Layer != "L1" || !strings.Contains(d.Reason, "需要人工修改: "+want) {
			t.Errorf("%s: fix %v conclusion %+v reason %q", id, d.Fix, d.Conclusion, d.Reason)
		}
	}
}

// A rule's conclusion carries the two axes, settled by the same Resolve as a model's: a config_drift conclusion takes its
// where from the drift items, its origin is out_of_band; a repository commit that the drift outranks does not make it
// gitops_change.
func TestRuleConclusionAxes(t *testing.T) {
	s := contract.Symptom{Target: contract.Target{Name: "web", Labels: map[string]string{
		"remedy_k8s_drift": "1", "remedy_k8s_drift_objects": "Deployment/web", "remedy_k8s_drift_kind": "Deployment", "remedy_k8s_drift_name": "web",
		"remedy_k8s_drift_diffs": "container web image remedy-zoo/api:1 (desired remedy-zoo/web:1)",
		contract.LabelChange:     "restart", contract.LabelChangeGitops: "1"}}}
	c := ruleAxes(&contract.Conclusion{Category: "config_drift", Layer: contract.L1Config}, s)
	if c.Where != "image" || c.Origin != "out_of_band" || c.OriginSource != "drift" {
		t.Errorf("%+v", c)
	}
	c = ruleAxes(&contract.Conclusion{Category: "traffic_spike"}, contract.Symptom{})
	if c.Where != "capacity" || c.Origin != "external" || c.OriginSource != "category" {
		t.Errorf("%+v", c)
	}
}

// A rule conclusion without an action of its own goes through axisrules.Decide: with the repository's fact (the commit
// changed the target, a rollout followed, a single-workload change in the fix surface) the candidate is to revert that
// commit; every other rule keeps what it had. (v5 web-pod-affinity-missing-peer: rule pod-unschedulable, a commit that
// only added an affinity, no candidate.)
func TestRuleConclusionThroughDecide(t *testing.T) {
	set, err := rule.LoadDir("../../rules")
	if err != nil {
		t.Fatal(err)
	}
	repo := func(paths, others string) map[string]string {
		return map[string]string{contract.LabelChange: "restart", contract.LabelChangeGitops: "1",
			contract.LabelRepoCommit: "abcdef123456", contract.LabelRepoCommitPaths: paths, contract.LabelRepoCommitOthers: others}
	}
	diag := func(id string, extra map[string]string) contract.Diagnosis {
		c, err := LoadCase("../../testdata/cases/" + id + ".json")
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range extra {
			c.Symptom.Target.Labels[k] = v
		}
		e := &Engine{Rules: set, Sources: casesrc.NewSources(c), Now: func() time.Time { return c.Symptom.StartsAt }}
		d, err := e.Diagnose(context.Background(), c.Symptom)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	// the scheduler's reason known, a commit that only added an affinity → revert candidate
	d := diag("k8s-pending-pvc-missing", repo("affinity", ""))
	if d.Rule != "pod-unschedulable" || d.Fix == nil || d.Fix.Plugin != "gitops" || d.Fix.Op != decide.OpRevertChange ||
		d.Conclusion.Where != "scheduling" || d.Conclusion.Origin != "gitops_change" || d.Conclusion.OriginSource != "repo" {
		t.Fatalf("revert: rule %s fix %+v conclusion %+v", d.Rule, d.Fix, d.Conclusion)
	}
	if !strings.Contains(d.Reason, "需要人工修改") || !strings.Contains(d.Reason, "撤销仓库里引入它的那次提交") || d.ReportOnly {
		t.Errorf("reason %q", d.Reason)
	}
	// no repository fact: the diagnosis is what it was (no fix, the manual text only)
	base := diag("k8s-pending-pvc-missing", nil)
	if base.Fix != nil || strings.Contains(base.Reason, "撤销") || base.Conclusion.Origin == "gitops_change" {
		t.Errorf("without repository facts: fix %+v reason %q conclusion %+v", base.Fix, base.Reason, base.Conclusion)
	}
	for name, l := range map[string]map[string]string{
		"the repository was looked at, no rollout followed": {contract.LabelChange: "restart", contract.LabelChangeGitops: "0", contract.LabelRepoCommit: "abcdef123456", contract.LabelRepoCommitPaths: "affinity"},
		"the commit also changed a Secret":                  repo("affinity", "Secret/db"),
		"the commit's fields are not scheduling's":          repo("containers[db].livenessProbe.httpGet.path", ""),
	} {
		if d := diag("k8s-pending-pvc-missing", l); d.Fix != nil {
			t.Errorf("%s: fix %+v", name, d.Fix)
		}
	}
	// a cause the action policy leaves to a human stays without an action, whatever the commit says
	d = diag("k8s-service-selector-recent", repo("selector", ""))
	if d.Fix != nil || d.ReportOnly != base.ReportOnly || d.Conclusion.Category != "network_issue" {
		t.Errorf("network rule: fix %+v report-only %v", d.Fix, d.ReportOnly)
	}
	// a rule with its own fix is not touched
	d = diag("probe-liveness-wrong-path", repo("containers[api].livenessProbe.httpGet.path", ""))
	if d.Fix == nil || d.Fix.Op != "set-probe" {
		t.Errorf("rule with its own fix: %+v", d.Fix)
	}
}

// The where vocabulary v0.2 reads a config_drift rule's where from the one drift table: a diff the old table did not
// know (args) gets a place; v1 (ruleAxes) leaves it to the category as before.
func TestRuleConclusionAxesVocab(t *testing.T) {
	s := contract.Symptom{Target: contract.Target{Name: "worker", Labels: map[string]string{
		"remedy_k8s_drift": "1", "remedy_k8s_drift_objects": "Deployment/worker",
		"remedy_k8s_drift_diffs": "container worker args --fast (desired --slow)"}}}
	c := &contract.Conclusion{Category: "config_drift", Layer: contract.L1Config}
	if off, v1 := ruleAxes(c, s), ruleAxesIn(decide.VocabV1, c, s); off.Where != "" || *off != *v1 {
		t.Errorf("v1: %+v %+v", off, v1)
	}
	if on := ruleAxesIn(decide.VocabV02, c, s); on.Where != "runtime_config" || on.Origin != "out_of_band" {
		t.Errorf("v0.2: %+v", on)
	}
}

// TestConfigRegressionRuleTakesCommitPlace: a config_regression rule (no place of its own, no fix of its own: a learned
// rule supplies the diagnosis) gets its place from the repository commit's changed fields, and the axis rules then
// decide the revert like for a model's conclusion; without a field that points to one place it stays without a fix.
func TestConfigRegressionRuleTakesCommitPlace(t *testing.T) {
	r := contract.Rule{Schema: "rule/v1", ID: "learned-gate", Category: "config_regression",
		When:     contract.RuleWhen{TargetKind: []string{"k8s-workload"}},
		Evidence: []contract.RuleEvidence{{Name: "pending", Source: "literal", Query: "$label_remedy_k8s_pending"}},
		Match:    "pending >= 1", Cause: "提交加了调度门", Layer: contract.L1Config, Manual: "撤销那次提交"}
	c, err := rule.Compile(r)
	if err != nil {
		t.Fatal(err)
	}
	set, err := rule.NewSet([]*rule.Compiled{c})
	if err != nil {
		t.Fatal(err)
	}
	diag := func(paths string, fx axisrules.Fixes) (string, string) {
		s := contract.Symptom{ID: "s1", Kind: "freshness-burn", Target: contract.Target{Kind: "k8s-workload", Name: "api", Labels: map[string]string{
			"remedy_k8s_pending": "1", contract.LabelChange: "rollout", contract.LabelChangeGitops: "1",
			contract.LabelRepoCommit: "2fe84c4e8500", contract.LabelRepoCommitPaths: paths}}}
		e := &Engine{Rules: set, Sources: ai.SourceMap{}, Fixes: fx}
		d, err := e.Diagnose(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		op := ""
		if d.Fix != nil {
			op = d.Fix.Plugin + "/" + d.Fix.Op
		}
		return d.Conclusion.Where, op
	}
	on := axisrules.Fixes{Origin: true}
	if w, op := diag("schedulingGates,strategy", on); w != "scheduling" || op != "gitops/revert-change" {
		t.Fatalf("scheduling gate commit: %q %q", w, op)
	}
	if w, op := diag("containers[api].env", on); w != "" || op != "" {
		t.Fatalf("env commit (several places): %q %q", w, op)
	}
	if w, op := diag("schedulingGates,strategy", axisrules.Fixes{}); w != "" || op != "" {
		t.Fatalf("without the origin part's scheduling surface: %q %q", w, op)
	}
}
