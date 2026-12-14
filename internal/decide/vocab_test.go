package decide

import (
	"reflect"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Off (the zero value, v1): the 17 places as before, admission is not a where, nothing resolves to it.
func TestVocabOffUnchanged(t *testing.T) {
	if len(Wheres) != 17 || !reflect.DeepEqual(VocabV1.Wheres(), Wheres) {
		t.Fatalf("Wheres changed: %v", Wheres)
	}
	if ValidWhere("admission") || VocabV1.ValidWhere("admission") {
		t.Error("admission valid with the vocabulary off")
	}
	if ValidWhere("node_component") || VocabV1.ValidWhere("node_component") {
		t.Error("node_component valid with the vocabulary off")
	}
	for _, w := range Wheres {
		if VocabV1.Desc(w) != WhereDesc[w] {
			t.Errorf("%s: description changed", w)
		}
	}
	// a model's admission is dropped for the category's where, exactly as ResolveFull did
	r := ResolveFullIn(VocabV1, "scheduling_failure", "admission", "out_of_band", Facts{})
	if r != ResolveFull("scheduling_failure", "admission", "out_of_band", Facts{}) || r.Where != Scheduling {
		t.Errorf("off: %+v", r)
	}
	for _, v := range []string{"", "v1"} {
		if x, err := ParseVocab(v); err != nil || x != VocabV1 || x.On() {
			t.Errorf("%q: %v %v", v, x, err)
		}
	}
	if _, err := ParseVocab("v2"); err == nil {
		t.Error("unknown vocabulary accepted")
	}
}

// On: admission appended at the end, kept from the model, reported (a cluster-level object), no drift finding needed.
func TestVocabV02Admission(t *testing.T) {
	ws := VocabV02.Wheres()
	if len(ws) != 18 || ws[17] != Admission || !reflect.DeepEqual(ws[:17], Wheres) {
		t.Fatalf("v0.2 wheres %v", ws)
	}
	if len(Wheres) != 17 {
		t.Fatal("Wheres changed by Wheres()")
	}
	if !VocabV02.ValidWhere("admission") || VocabV02.Desc(Admission) == "" {
		t.Error("admission")
	}
	if !strings.Contains(VocabV02.Desc(StrayObject), "Never a constraint object") || strings.Contains(VocabV1.Desc(StrayObject), "constraint") {
		t.Error("stray_object description")
	}
	r := ResolveFullIn(VocabV02, "unknown", "admission", "out_of_band", Facts{})
	if r.Where != Admission || r.Origin != OutOfBand || r.Unverified || r.Source != SourceModel {
		t.Errorf("out_of_band admission without drift: %+v", r)
	}
	r = ResolveFullIn(VocabV02, "scheduling_failure", "admission", "gitops_change", Facts{Rollout: true, Repo: RepoYes, CommitPaths: []string{"(object)"}})
	if r.Where != Admission || r.Origin != GitopsChange {
		t.Errorf("a policy that came in by a commit: %+v", r)
	}
	for _, o := range []Origin{GitopsChange, OutOfBand, NoChange, UnknownO} {
		in := Input{Category: "unknown", Axes: Axes{Where: Admission, Origin: o}, Facts: repoYes,
			Fix: &contract.FixSpec{Plugin: "gitops", Op: "set-resources"}, Template: true}
		if d := Decide(in); d.Kind != ReportOnly {
			t.Errorf("admission/%s: %+v", o, d)
		}
		if e := Expected(TierDefault, Axes{Where: Admission, Origin: o}, true); e != "report-only" {
			t.Errorf("Expected admission/%s: %s", o, e)
		}
	}
}

// v0.3: v0.2 with node_component appended after admission, kept from the model, reported (a node / control-plane
// component), no drift finding needed; v0.2 does not know it.
func TestVocabV03NodeComponent(t *testing.T) {
	v, err := ParseVocab("v0.3")
	if err != nil || v != VocabV03 || !v.On() {
		t.Fatalf("parse: %q %v", v, err)
	}
	ws := VocabV03.Wheres()
	if len(ws) != 19 || ws[18] != NodeComponent || !reflect.DeepEqual(ws[:18], VocabV02.Wheres()) {
		t.Fatalf("v0.3 wheres %v", ws)
	}
	if len(Wheres) != 17 || len(VocabV02.Wheres()) != 18 {
		t.Fatal("Wheres / v0.2 changed by v0.3")
	}
	for _, w := range VocabV02.Wheres() {
		if !VocabV03.ValidWhere(string(w)) || VocabV03.Desc(w) != VocabV02.Desc(w) {
			t.Errorf("v0.3 lost or changed %s", w)
		}
	}
	if !VocabV03.ValidWhere("node_component") || !strings.Contains(VocabV03.Desc(NodeComponent), "kubelet") {
		t.Error("node_component")
	}
	r := ResolveFullIn(VocabV03, "unknown", "node_component", "out_of_band", Facts{})
	if r.Where != NodeComponent || r.Origin != OutOfBand || r.Unverified || r.Source != SourceModel {
		t.Errorf("out_of_band node_component without drift: %+v", r)
	}
	for _, o := range []Origin{GitopsChange, OutOfBand, NoChange, UnknownO, External} {
		in := Input{Category: "unknown", Axes: Axes{Where: NodeComponent, Origin: o}, Facts: repoYes,
			Fix: &contract.FixSpec{Plugin: "gitops", Op: "set-resources"}, Template: true}
		if d := Decide(in); d.Kind != ReportOnly {
			t.Errorf("node_component/%s: %+v", o, d)
		}
		if e := Expected(TierDefault, Axes{Where: NodeComponent, Origin: o}, true); e != "report-only" {
			t.Errorf("Expected node_component/%s: %s", o, e)
		}
	}
	// negative: v0.2 does not know the place; a model's node_component is dropped for the category's where, as off
	if VocabV02.ValidWhere("node_component") {
		t.Error("node_component valid in v0.2")
	}
	for _, v := range []Vocab{VocabV1, VocabV02} {
		r := ResolveFullIn(v, "scheduling_failure", "node_component", "out_of_band", Facts{})
		if r.Where != Scheduling || r != ResolveFullIn(v, "scheduling_failure", "", "out_of_band", Facts{}) {
			t.Errorf("%q: %+v", v, r)
		}
	}
	// the allow-list takes the newest vocabulary's places
	if err := (&AllowPolicy{Rules: []AllowRule{{Where: "node_component", Actions: []string{}}}}).Validate(); err != nil {
		t.Error(err)
	}
}

// The drift table: v1 is WhereOfDrift as it was; v0.2 the one table (the platform's reading, then the scorer's
// keywords).
func TestWhereOfDriftIn(t *testing.T) {
	for _, c := range []struct {
		diffs  string
		v1, v2 Where
	}{
		{"replicas 0 (desired 2)", Capacity, Capacity},
		{"container web image a:1 (desired a:2)", Image, Image},
		{"container api limits.cpu 3m (desired 200m)", Resources, Resources},
		{"container api readinessProbe path /x (desired /ready)", Probe, Probe},
		{"nodeSelector a=b (not in the repository)", Scheduling, Scheduling},
		{"selector app=x (desired app=api)", Network, Network},
		{"port 80 targetPort 9100 (desired 8080)", Network, Network},
		{"container worker env WORK_TIME 45s (desired 1s)", RuntimeConfig, RuntimeConfig},
		{"container worker args --x (desired --y)", "", RuntimeConfig},
		{"container worker volumeMounts secret-vol (not in the repository)", "", StartupConfig},
		{"configMap worker-settings data changed", "", StartupConfig},
		{"tolerations node.kubernetes.io/x:NoSchedule set out of band by kubectl (not in the repository)", Scheduling, Scheduling},
		{"spec.something set out of band by kubectl (not in the repository)", "", ""},
		{"", "", ""},
	} {
		if got := WhereOfDriftIn(VocabV1, c.diffs); got != c.v1 || got != WhereOfDrift(c.diffs) {
			t.Errorf("v1 %q: %q, want %q", c.diffs, got, c.v1)
		}
		if got := WhereOfDriftIn(VocabV02, c.diffs); got != c.v2 {
			t.Errorf("v0.2 %q: %q, want %q", c.diffs, got, c.v2)
		}
		if got := WhereOfDriftIn(VocabV03, c.diffs); got != c.v2 {
			t.Errorf("v0.3 %q: %q, want %q (the same table as v0.2)", c.diffs, got, c.v2)
		}
	}
}

// Actions naming one op: gitops/resync allows the resync and nothing else; revert and fix keep their meaning.
func TestAllowOps(t *testing.T) {
	p := &AllowPolicy{Rules: []AllowRule{{Where: "admission", Actions: []string{}}}, Default: []string{ActionRevert, "gitops/resync"}}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	keep := func(op string) Input {
		return Input{Category: "config_drift", Axes: Axes{Where: Resources, Origin: OutOfBand}, Allow: p,
			Fix: &contract.FixSpec{Plugin: "gitops", Op: op}}
	}
	if d := Decide(keep("resync")); d.Kind != Keep {
		t.Errorf("resync: %+v", d)
	}
	if d := Decide(keep("set-resources")); d.Kind != ReportOnly || !strings.Contains(d.Policy, "fix (gitops/set-resources)") {
		t.Errorf("set-resources: %+v", d)
	}
	if d := Decide(Input{Category: "runtime_config_value", Axes: Axes{Where: RuntimeConfig, Origin: GitopsChange}, Facts: repoYes, Allow: p}); d.Kind != Revert {
		t.Errorf("revert: %+v", d)
	}
	// gitops/revert-change is the revert's op
	q := &AllowPolicy{Default: []string{"gitops/revert-change"}}
	if d := Decide(Input{Category: "runtime_config_value", Axes: Axes{Where: RuntimeConfig, Origin: GitopsChange}, Facts: repoYes, Allow: q}); d.Kind != Revert {
		t.Errorf("revert by op: %+v", d)
	}
	for _, bad := range []*AllowPolicy{
		{Default: []string{"gitops/"}}, {Default: []string{"/resync"}}, {Default: []string{"gitops/Resync"}},
		{Mitigations: []string{"rollback"}}, {Rules: []AllowRule{{Where: "cluster", Actions: []string{}}}},
	} {
		if bad.Validate() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

// Final: the allow-list over the finished diagnosis — a rule's own fix, a mitigation; nil policy changes nothing.
func TestAllowFinal(t *testing.T) {
	diag := func(by, cat, where string, fix, mit string) *contract.Diagnosis {
		d := &contract.Diagnosis{By: by, Conclusion: &contract.Conclusion{Category: cat, Where: where, Confidence: 0.9}}
		if fix != "" {
			d.Fix = &contract.FixSpec{Plugin: "gitops", Op: fix}
			d.Target = &contract.Target{Name: "x"}
		}
		if mit != "" {
			d.Mitigation = &contract.Mitigation{Fix: contract.FixSpec{Plugin: "gitops", Op: mit}}
		}
		return d
	}
	var off *AllowPolicy
	d := diag("rule", "probe_misconfiguration", "probe", "set-probe", "rollback")
	if a, b := off.Final(d); a != "" || b != "" || d.Fix == nil || d.Mitigation.ReportOnly {
		t.Errorf("off: %+v", d)
	}
	p := &AllowPolicy{Default: []string{ActionRevert, "gitops/resync"}}
	d = diag("rule", "probe_misconfiguration", "probe", "set-probe", "rollback")
	if a, b := p.Final(d); a == "" || b != "" || d.Fix != nil || d.Target != nil || !d.ReportOnly || d.Mitigation.ReportOnly {
		t.Errorf("rule fix: %q %q %+v (mitigations not set: not checked)", a, b, d)
	}
	d = diag("ai", "config_drift", "resources", "resync", "")
	if a, _ := p.Final(d); a != "" || d.Fix == nil || d.ReportOnly {
		t.Errorf("resync allowed: %+v", d)
	}
	d = diag("ai", "runtime_config_value", "runtime_config", "revert-change", "")
	if a, _ := p.Final(d); a != "" || d.Fix == nil {
		t.Errorf("revert allowed: %+v", d)
	}
	p.Mitigations = []string{}
	d = diag("ai", "bad_deployment", "code", "", "rollback")
	m := d.Mitigation
	if _, b := p.Final(d); b == "" || !d.Mitigation.ReportOnly || m.ReportOnly {
		t.Errorf("mitigation: %+v (the original must not change)", d.Mitigation)
	}
	p.Mitigations = []string{"gitops/rollback"}
	d = diag("ai", "bad_deployment", "code", "", "rollback")
	if _, b := p.Final(d); b != "" || d.Mitigation.ReportOnly {
		t.Errorf("listed mitigation: %+v", d.Mitigation)
	}
	// threshold: an AI conclusion below it; a rule has no confidence
	p = &AllowPolicy{MinConfidence: 0.95}
	if a, _ := p.Final(diag("ai", "config_drift", "resources", "resync", "")); a == "" {
		t.Error("AI below threshold")
	}
	if a, _ := p.Final(diag("rule", "config_drift", "resources", "resync", "")); a != "" {
		t.Error("a rule is not held to the threshold")
	}
}
