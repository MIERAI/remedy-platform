package recentcommit

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

// fx: the decision switches as the server sets them by default.
var fx = axisrules.Fixes{Origin: true, StrayOverDrift: true, DriftMemory: true}

// sym: a symptom of kind on workload web whose most recent repository commit changed paths, lead seconds before it,
// rolled out (restart), the repository finding 1.
func sym(kind, paths, lead string, extra ...string) contract.Symptom {
	l := map[string]string{
		contract.LabelChange:            "restart",
		contract.LabelChangeGitops:      "1",
		contract.LabelRepoCommit:        "abcdef123456",
		contract.LabelRepoCommitLead:    lead,
		contract.LabelRepoCommitPaths:   paths,
		contract.LabelRepoCommitOthers:  "",
		contract.LabelRepoCommitSubject: "ignored: the subject is never read",
	}
	for i := 0; i+1 < len(extra); i += 2 {
		l[extra[i]] = extra[i+1]
	}
	return contract.Symptom{ID: "s1", Kind: kind, Target: contract.Target{Kind: "k8s-workload", Name: "web", Namespace: "ns", Labels: l}}
}

func revertOf(t *testing.T, d contract.Diagnosis, ok bool, where string) {
	t.Helper()
	if !ok {
		t.Fatalf("abstained: %s", d.Reason)
	}
	if d.Fix == nil || d.Fix.Plugin != "gitops" || d.Fix.Op != decide.OpRevertChange || d.ReportOnly {
		t.Fatalf("no revert: %+v (%s)", d.Fix, d.Reason)
	}
	c := d.Conclusion
	if c.Where != where || c.Origin != string(decide.GitopsChange) || c.OriginSource != axisrules.SourceRepo || d.Rule != RuleID || d.By != "rule" {
		t.Fatalf("conclusion %+v rule %s by %s", c, d.Rule, d.By)
	}
	if d.Target != nil {
		t.Fatalf("target %+v: a revert of the alerting workload's own commit", d.Target)
	}
}

// A pull policy change before pods stopped becoming ready: the image place, reverted (no image change to roll back).
func TestPullPolicyReverted(t *testing.T) {
	d, ok := Stage{Fixes: fx}.Conclude(sym("pod-not-ready", "containers[web].imagePullPolicy", "27"))
	revertOf(t, d, ok, string(decide.Image))
	if d.Conclusion.Category != "image_config_error" {
		t.Errorf("category %s", d.Conclusion.Category)
	}
}

// A scheduling gate (with a field no fault comes from) before a freshness SLO burned: the scheduling place (its full
// surface with Fixes.Origin); the rollout strategy is not fault related and does not get in the way.
func TestSchedulingGateReverted(t *testing.T) {
	d, ok := Stage{Fixes: fx}.Conclude(sym("freshness-burn", "schedulingGates,strategy", "61", contract.LabelChange, "rollout"))
	revertOf(t, d, ok, string(decide.Scheduling))
}

// hostAliases is in no fix surface unless revert_network_fields is on; with it the network place reverts, and an
// allow-list that leaves network to a human makes it report-only with the policy's reason.
func TestHostAliases(t *testing.T) {
	s := sym("availability-burn", "hostAliases", "43")
	if d, ok := (Stage{Fixes: fx}).Conclude(s); ok || !strings.Contains(d.Reason, "hostAliases") {
		t.Fatalf("network fields off: %v %+v", ok, d)
	}
	net := fx
	net.RevertNetworkFields = true
	d, ok := Stage{Fixes: net}.Conclude(s)
	revertOf(t, d, ok, string(decide.Network))
	allow := &decide.AllowPolicy{Rules: []decide.AllowRule{{Where: "network", Actions: []string{}}}, Default: []string{"revert", "gitops/resync"}}
	d, ok = Stage{Fixes: net, Allow: allow}.Conclude(s)
	if !ok || d.Fix != nil || !d.ReportOnly || d.Conclusion.Where != string(decide.Network) {
		t.Fatalf("allow-list: %v %+v", ok, d)
	}
}

// revert_only_cause: a commit that also changed a fault-related field outside the chosen place's surface is reported,
// not reverted; without the switch the same commit is reverted.
func TestRevertOnlyCause(t *testing.T) {
	s := sym("pod-not-ready", "containers[web].env[MODE],containers[web].resources", "30")
	d, ok := Stage{Fixes: fx}.Conclude(s)
	revertOf(t, d, ok, string(decide.StartupConfig))
	only := fx
	only.RevertOnlyCause = true
	d, ok = Stage{Fixes: only}.Conclude(s)
	if !ok || d.Fix != nil || !d.ReportOnly || d.Conclusion.Where != string(decide.StartupConfig) {
		t.Fatalf("revert_only_cause: %v %+v", ok, d)
	}
	// only a condition: the referenced configuration was written outside the repository after the commit
	d, ok = Stage{Fixes: only}.Conclude(sym("crash-loop", "containers[web].env[MODE]", "30", "remedy_change_config_refs", "1"))
	if !ok || d.Fix != nil || !d.ReportOnly {
		t.Fatalf("only a condition: %v %+v", ok, d)
	}
}

// The facts that must all hold; any missing → abstain with a reason.
func TestAbstains(t *testing.T) {
	for name, s := range map[string]contract.Symptom{
		"no repository finding": sym("pod-not-ready", "containers[web].imagePullPolicy", "27", contract.LabelChangeGitops, "0"),
		"no repository fact":    sym("pod-not-ready", "containers[web].imagePullPolicy", "27", contract.LabelChangeGitops, ""),
		"lead too long":         sym("pod-not-ready", "containers[web].imagePullPolicy", "1801"),
		"lead negative":         sym("pod-not-ready", "containers[web].imagePullPolicy", "-5"),
		"lead missing":          sym("pod-not-ready", "containers[web].imagePullPolicy", ""),
		"other objects":         sym("pod-not-ready", "containers[web].imagePullPolicy", "27", contract.LabelRepoCommitOthers, "Secret/db"),
		"paths cut":             sym("pod-not-ready", "containers[web].imagePullPolicy,…", "27"),
		"paths unknown":         sym("pod-not-ready", "", "27"),
		"only non-fault fields": sym("pod-not-ready", "strategy,template.metadata.annotations", "27"),
		"field outside family":  sym("cpu-throttling", "containers[web].imagePullPolicy", "27"),
		"family not read":       sym("volume-filling", "containers[web].resources", "27"),
		"drift on target":       sym("pod-not-ready", "containers[web].imagePullPolicy", "27", "remedy_k8s_drift", "1", "remedy_k8s_drift_objects", "Deployment/web"),
		"pods changed in place": sym("pod-not-ready", "containers[web].imagePullPolicy", "27", "remedy_k8s_pod_mutated", "1"),
	} {
		d, ok := Stage{Fixes: fx}.Conclude(s)
		if ok || d.Reason == "" || d.Fix != nil {
			t.Errorf("%s: ok %v %+v", name, ok, d)
		}
	}
	s := sym("pod-not-ready", "containers[web].imagePullPolicy", "27")
	s.Target.Kind = "Service"
	if _, ok := (Stage{Fixes: fx}).Conclude(s); ok {
		t.Error("a Service target concluded")
	}
}

// A tie between places goes to the family's order: resources alone is the resources place, not scheduling.
func TestPlaceTie(t *testing.T) {
	d, ok := Stage{Fixes: fx}.Conclude(sym("pod-not-ready", "containers[web].resources", "30"))
	revertOf(t, d, ok, string(decide.Resources))
}

func TestFamilies(t *testing.T) {
	if len(Families()) != 13 {
		t.Errorf("families %v", Families())
	}
}
