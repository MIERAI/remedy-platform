package diagnose

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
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
