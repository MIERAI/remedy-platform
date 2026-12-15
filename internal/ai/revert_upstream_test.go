package ai

import (
	"reflect"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

// The alerting web has no rollout of its own; the localization found postgres with its own commit and rollout.
func upstreamSym(labels map[string]string) contract.Symptom {
	l := map[string]string{contract.LabelChange: "none", contract.LabelChangeGitops: "0"}
	for k, v := range labels {
		l[k] = v
	}
	return contract.Symptom{ID: "inc-1", Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web", Repo: "/repo", Labels: l}}
}

var deplocPostgres = map[string]string{"remedy_deploc_suspect": "StatefulSet/postgres", "remedy_deploc_change": "1",
	"remedy_deploc_commit": "abcdef123456", "remedy_deploc_paths": "nodeSelector"}

func upstreamDiag(culprit string) *contract.Diagnosis {
	return &contract.Diagnosis{By: "ai", Conclusion: &contract.Conclusion{Category: "scheduling_failure", Where: "scheduling",
		Origin: "gitops_change", Layer: contract.L1Config, Confidence: 0.8, CulpritObject: culprit}}
}

var fxServer = axisrules.Fixes{Origin: true, StrayOverDrift: true, DriftMemory: true}

func TestApplyAxesRevertUpstream(t *testing.T) {
	on := fxServer
	on.RevertUpstream = true
	d := &Diagnoser{Vocab: decide.VocabV03, Fixes: on}
	diag := upstreamDiag("StatefulSet/shop/postgres")
	d.applyAxes(diag, upstreamSym(deplocPostgres))
	want := &contract.FixSpec{Plugin: "gitops", Op: decide.OpRevertChange, Fields: map[string]any{"kind": "StatefulSet", "name": "postgres"}}
	c := diag.Conclusion
	if diag.ReportOnly || !reflect.DeepEqual(diag.Fix, want) || c.Origin != "gitops_change" || c.OriginSource != axisrules.SourceRepo ||
		diag.Target == nil || diag.Target.Name != "postgres" || diag.Target.Namespace != "shop" || !strings.Contains(diag.Reason, "postgres") {
		t.Fatalf("%+v / %+v / %+v", diag, c, diag.Target)
	}
	// the upstream facts' list (no localization) backs it the same way
	diag = upstreamDiag("Deployment/shop/postgres")
	d.applyAxes(diag, upstreamSym(map[string]string{"remedy_change_upstream": "postgres", "remedy_change_upstream_paths": "nodeSelector"}))
	if diag.Fix == nil || diag.Fix.Fields["name"] != "postgres" || diag.Fix.Fields["kind"] != "Deployment" {
		t.Fatalf("upstream list: %+v", diag.Fix)
	}

	// refusals: each behaves exactly as without the switch
	off := &Diagnoser{Vocab: decide.VocabV03, Fixes: fxServer}
	for _, c := range []struct {
		name    string
		culprit string
		labels  map[string]string
	}{
		{"no facts for the culprit", "StatefulSet/shop/postgres", nil},
		{"facts for another workload", "StatefulSet/shop/redis", deplocPostgres},
		{"another namespace", "StatefulSet/other/postgres", deplocPostgres},
		{"not a workload", "Service/shop/postgres", deplocPostgres},
		{"the target itself", "Deployment/shop/web", deplocPostgres},
		{"no culprit", "", deplocPostgres},
		{"commit paths outside the place", "StatefulSet/shop/postgres", map[string]string{"remedy_deploc_suspect": "StatefulSet/postgres",
			"remedy_deploc_change": "1", "remedy_deploc_paths": "containers[pg].livenessProbe.httpGet.path"}},
	} {
		a, b := upstreamDiag(c.culprit), upstreamDiag(c.culprit)
		d.applyAxes(a, upstreamSym(c.labels))
		off.applyAxes(b, upstreamSym(c.labels))
		if !reflect.DeepEqual(a, b) || (a.Fix != nil && a.Fix.Fields["name"] != nil) {
			t.Errorf("%s: on %+v / off %+v", c.name, a, b)
		}
	}
}

// With the switch off the model naming the upstream culprit changes nothing (the axes are applied on the target's own facts).
func TestApplyAxesRevertUpstreamOff(t *testing.T) {
	d := &Diagnoser{Vocab: decide.VocabV03, Fixes: fxServer}
	diag := upstreamDiag("StatefulSet/shop/postgres")
	d.applyAxes(diag, upstreamSym(deplocPostgres))
	if diag.Fix != nil && diag.Fix.Op == decide.OpRevertChange {
		t.Fatalf("revert with the switch off: %+v", diag.Fix)
	}
	if diag.Target != nil {
		t.Fatalf("target %+v", diag.Target)
	}
}
