package server

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/pipeline"
)

const rcBase = "recent_change: {source: prometheus}\nworkload_spec: true\n"

// rcOnPipeline: rcBase for pipelineBase (which already sets workload_spec).
const rcOnPipeline = "recent_change: {source: prometheus}\n"

// action_policy.revert_recent_commit: on by default with recent_change and workload_spec (defaults.go), off without
// them (no error); written false = off (no stage, the effective policy as before); on, the stage is the last
// model-free stage, can be named in pipeline.diagnose, written true needs recent_change and workload_spec, and it is a
// default switch (no load-time warning).
func TestRevertRecentCommitConfig(t *testing.T) {
	off, err := loadYAML(t, pipelineBase+rcOnPipeline+"action_policy: {revert_recent_commit: false}\n")
	if err != nil {
		t.Fatal(err)
	}
	def, err := loadYAML(t, pipelineBase+rcOnPipeline)
	if err != nil {
		t.Fatal(err)
	}
	if def.recentCommitStage() == nil {
		t.Errorf("not on by default with recent_change and workload_spec")
	}
	if noRC, err := loadYAML(t, pipelineBase); err != nil || noRC.recentCommitStage() != nil {
		t.Errorf("without recent_change: err %v, stage %v (want off, no error)", err, err == nil && noRC.recentCommitStage() != nil)
	}
	on, err := loadYAML(t, pipelineBase+rcOnPipeline+"action_policy: {revert_recent_commit: true}\n")
	if err != nil {
		t.Fatal(err)
	}
	if off.recentCommitStage() != nil || len(off.unverifiedOn()) != 2 { // differential, dep_localization
		t.Fatalf("off: stage %v, unverified %v", off.recentCommitStage() != nil, off.unverifiedOn())
	}
	if !reflect.DeepEqual(off.modelFreeStageNames(), []string{"differential", "dep_localization"}) ||
		!reflect.DeepEqual(on.modelFreeStageNames(), []string{"differential", "dep_localization", "recent_commit"}) ||
		len(on.modelFreeStages()) != 3 {
		t.Fatalf("stage names %v / %v", off.modelFreeStageNames(), on.modelFreeStageNames())
	}
	po, do, _ := off.EffectivePolicy()
	pn, dn, _ := on.EffectivePolicy()
	if po != pn || do != dn {
		t.Errorf("the switch changed the effective policy")
	}
	for _, s := range on.unverifiedOn() {
		if s.Key == "action_policy.revert_recent_commit" {
			t.Errorf("still an unverified switch: %v", on.unverifiedOn())
		}
	}
	if _, err := loadYAML(t, labBase+"recent_change: {source: prometheus}\naction_policy: {revert_recent_commit: true}\n"); err == nil || !strings.Contains(err.Error(), "needs recent_change and workload_spec") {
		t.Errorf("without workload_spec: %v", err)
	}
	for body, want := range map[string]string{
		"action_policy: {revert_recent_commit: true}\n":                                                                                "needs recent_change and workload_spec",
		rcOnPipeline + "action_policy: {revert_recent_commit: false}\npipeline: {diagnose: [rules, recent_commit]}\n":                  "not configured",
		rcOnPipeline + "action_policy: {revert_recent_commit: true}\npipeline: {diagnose: [rules, recent_commit, dep_localization]}\n": "",
	} {
		_, err := loadYAML(t, pipelineBase+body)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%q: %v, want %q", body, err, want)
		}
	}
}

// The engine with the switch on and no rule matching: the stage reverts the alerting workload's commit; the allow-list
// of the configuration applies (network left to a human → report-only).
func TestRevertRecentCommitEngine(t *testing.T) {
	dir := t.TempDir()
	body := "sources: {prometheus: {type: prometheus, url: 'http://x'}}\nrules: [" + dir + "]\n" + rcBase +
		"action_policy:\n  revert_recent_commit: true\n  revert_network_fields: true\n  allow: {rules: [{where: network, actions: []}], default: [revert, gitops/resync]}\n"
	c, err := loadYAML(t, body)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := ruleEngine(c, Sources{})
	if err != nil || !reflect.DeepEqual(pipeline.Names(eng.Stages), []string{"recent_commit"}) {
		t.Fatalf("%v %v", err, eng)
	}
	sym := func(kind, paths string) contract.Symptom {
		return contract.Symptom{ID: "s", Kind: kind, Target: contract.Target{Kind: "k8s-workload", Name: "api", Namespace: "ns",
			Labels: map[string]string{contract.LabelChange: "restart", contract.LabelChangeGitops: "1", contract.LabelRepoCommit: "abcdef123456",
				contract.LabelRepoCommitLead: "27", contract.LabelRepoCommitPaths: paths, contract.LabelRepoCommitOthers: ""}}}
	}
	d, err := eng.Diagnose(context.Background(), sym("pod-not-ready", "containers[api].imagePullPolicy"))
	if err != nil || d.Fix == nil || d.Fix.Op != "revert-change" || d.ReportOnly || d.Rule != "recent-commit-revert" {
		t.Fatalf("%v %+v", err, d)
	}
	d, err = eng.Diagnose(context.Background(), sym("availability-burn", "hostAliases"))
	if err != nil || d.Fix != nil || !d.ReportOnly || d.Conclusion == nil || d.Conclusion.Where != "network" {
		t.Fatalf("allow-list: %v %+v", err, d)
	}
}
