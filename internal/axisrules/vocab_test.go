package axisrules

import (
	"reflect"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/decide"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Off (the zero value, v1): the 17 places as before, admission is not a where, nothing resolves to it.
func TestVocabOffUnchanged(t *testing.T) {
	if len(decide.Wheres) != 17 || !reflect.DeepEqual(decide.VocabV1.Wheres(), decide.Wheres) {
		t.Fatalf("Wheres changed: %v", decide.Wheres)
	}
	if decide.ValidWhere("admission") || decide.VocabV1.ValidWhere("admission") {
		t.Error("admission valid with the vocabulary off")
	}
	if decide.ValidWhere("node_component") || decide.VocabV1.ValidWhere("node_component") {
		t.Error("node_component valid with the vocabulary off")
	}
	for _, w := range decide.Wheres {
		if decide.VocabV1.Desc(w) != decide.WhereDesc[w] {
			t.Errorf("%s: description changed", w)
		}
	}
	// a model's admission is dropped for the category's where, exactly as ResolveFull did
	r := ResolveFullIn(decide.VocabV1, "scheduling_failure", "admission", "out_of_band", Facts{})
	if r != ResolveFull("scheduling_failure", "admission", "out_of_band", Facts{}) || r.Where != decide.Scheduling {
		t.Errorf("off: %+v", r)
	}
	for _, v := range []string{"", "v1"} {
		if x, err := decide.ParseVocab(v); err != nil || x != decide.VocabV1 || x.On() {
			t.Errorf("%q: %v %v", v, x, err)
		}
	}
	if _, err := decide.ParseVocab("v2"); err == nil {
		t.Error("unknown vocabulary accepted")
	}
}

// On: admission appended at the end, kept from the model, reported (a cluster-level object), no drift finding needed.
func TestVocabV02Admission(t *testing.T) {
	ws := decide.VocabV02.Wheres()
	if len(ws) != 18 || ws[17] != decide.Admission || !reflect.DeepEqual(ws[:17], decide.Wheres) {
		t.Fatalf("v0.2 wheres %v", ws)
	}
	if len(decide.Wheres) != 17 {
		t.Fatal("Wheres changed by Wheres()")
	}
	if !decide.VocabV02.ValidWhere("admission") || decide.VocabV02.Desc(decide.Admission) == "" {
		t.Error("admission")
	}
	if !strings.Contains(decide.VocabV02.Desc(decide.StrayObject), "Never a constraint object") || strings.Contains(decide.VocabV1.Desc(decide.StrayObject), "constraint") {
		t.Error("stray_object description")
	}
	r := ResolveFullIn(decide.VocabV02, "unknown", "admission", "out_of_band", Facts{})
	if r.Where != decide.Admission || r.Origin != decide.OutOfBand || r.Unverified || r.Source != SourceModel {
		t.Errorf("out_of_band admission without drift: %+v", r)
	}
	r = ResolveFullIn(decide.VocabV02, "scheduling_failure", "admission", "gitops_change", Facts{Rollout: true, Repo: RepoYes, CommitPaths: []string{"(object)"}})
	if r.Where != decide.Admission || r.Origin != decide.GitopsChange {
		t.Errorf("a policy that came in by a commit: %+v", r)
	}
	for _, o := range []decide.Origin{decide.GitopsChange, decide.OutOfBand, decide.NoChange, decide.UnknownO} {
		in := Input{Category: "unknown", Axes: decide.Axes{Where: decide.Admission, Origin: o}, Facts: repoYes,
			Fix: &contract.FixSpec{Plugin: "gitops", Op: "set-resources"}, Template: true}
		if d := Decide(in); d.Kind != decide.ReportOnly {
			t.Errorf("admission/%s: %+v", o, d)
		}
		if e := Expected(decide.TierDefault, decide.Axes{Where: decide.Admission, Origin: o}, true); e != "report-only" {
			t.Errorf("Expected admission/%s: %s", o, e)
		}
	}
}

// v0.3: v0.2 with node_component appended after admission, kept from the model, reported (a node / control-plane
// component), no drift finding needed; v0.2 does not know it.
func TestVocabV03NodeComponent(t *testing.T) {
	v, err := decide.ParseVocab("v0.3")
	if err != nil || v != decide.VocabV03 || !v.On() {
		t.Fatalf("parse: %q %v", v, err)
	}
	ws := decide.VocabV03.Wheres()
	if len(ws) != 19 || ws[18] != decide.NodeComponent || !reflect.DeepEqual(ws[:18], decide.VocabV02.Wheres()) {
		t.Fatalf("v0.3 wheres %v", ws)
	}
	if len(decide.Wheres) != 17 || len(decide.VocabV02.Wheres()) != 18 {
		t.Fatal("Wheres / v0.2 changed by v0.3")
	}
	for _, w := range decide.VocabV02.Wheres() {
		if !decide.VocabV03.ValidWhere(string(w)) || decide.VocabV03.Desc(w) != decide.VocabV02.Desc(w) {
			t.Errorf("v0.3 lost or changed %s", w)
		}
	}
	if !decide.VocabV03.ValidWhere("node_component") || !strings.Contains(decide.VocabV03.Desc(decide.NodeComponent), "kubelet") {
		t.Error("node_component")
	}
	r := ResolveFullIn(decide.VocabV03, "unknown", "node_component", "out_of_band", Facts{})
	if r.Where != decide.NodeComponent || r.Origin != decide.OutOfBand || r.Unverified || r.Source != SourceModel {
		t.Errorf("out_of_band node_component without drift: %+v", r)
	}
	for _, o := range []decide.Origin{decide.GitopsChange, decide.OutOfBand, decide.NoChange, decide.UnknownO, decide.External} {
		in := Input{Category: "unknown", Axes: decide.Axes{Where: decide.NodeComponent, Origin: o}, Facts: repoYes,
			Fix: &contract.FixSpec{Plugin: "gitops", Op: "set-resources"}, Template: true}
		if d := Decide(in); d.Kind != decide.ReportOnly {
			t.Errorf("node_component/%s: %+v", o, d)
		}
		if e := Expected(decide.TierDefault, decide.Axes{Where: decide.NodeComponent, Origin: o}, true); e != "report-only" {
			t.Errorf("Expected node_component/%s: %s", o, e)
		}
	}
	// negative: v0.2 does not know the place; a model's node_component is dropped for the category's where, as off
	if decide.VocabV02.ValidWhere("node_component") {
		t.Error("node_component valid in v0.2")
	}
	for _, v := range []decide.Vocab{decide.VocabV1, decide.VocabV02} {
		r := ResolveFullIn(v, "scheduling_failure", "node_component", "out_of_band", Facts{})
		if r.Where != decide.Scheduling || r != ResolveFullIn(v, "scheduling_failure", "", "out_of_band", Facts{}) {
			t.Errorf("%q: %+v", v, r)
		}
	}
	// the allow-list takes the newest vocabulary's places
	if err := (&decide.AllowPolicy{Rules: []decide.AllowRule{{Where: "node_component", Actions: []string{}}}}).Validate(); err != nil {
		t.Error(err)
	}
}

// The drift table: v1 is WhereOfDrift as it was; v0.2 the one table (the platform's reading, then the scorer's
// keywords).
func TestWhereOfDriftIn(t *testing.T) {
	for _, c := range []struct {
		diffs  string
		v1, v2 decide.Where
	}{
		{"replicas 0 (desired 2)", decide.Capacity, decide.Capacity},
		{"container web image a:1 (desired a:2)", decide.Image, decide.Image},
		{"container api limits.cpu 3m (desired 200m)", decide.Resources, decide.Resources},
		{"container api readinessProbe path /x (desired /ready)", decide.Probe, decide.Probe},
		{"nodeSelector a=b (not in the repository)", decide.Scheduling, decide.Scheduling},
		{"selector app=x (desired app=api)", decide.Network, decide.Network},
		{"port 80 targetPort 9100 (desired 8080)", decide.Network, decide.Network},
		{"container worker env WORK_TIME 45s (desired 1s)", decide.RuntimeConfig, decide.RuntimeConfig},
		{"container worker args --x (desired --y)", "", decide.RuntimeConfig},
		{"container worker volumeMounts secret-vol (not in the repository)", "", decide.StartupConfig},
		{"configMap worker-settings data changed", "", decide.StartupConfig},
		{"tolerations node.kubernetes.io/x:NoSchedule set out of band by kubectl (not in the repository)", decide.Scheduling, decide.Scheduling},
		{"spec.something set out of band by kubectl (not in the repository)", "", ""},
		{"", "", ""},
	} {
		if got := WhereOfDriftIn(decide.VocabV1, c.diffs); got != c.v1 || got != WhereOfDrift(c.diffs) {
			t.Errorf("v1 %q: %q, want %q", c.diffs, got, c.v1)
		}
		if got := WhereOfDriftIn(decide.VocabV02, c.diffs); got != c.v2 {
			t.Errorf("v0.2 %q: %q, want %q", c.diffs, got, c.v2)
		}
		if got := WhereOfDriftIn(decide.VocabV03, c.diffs); got != c.v2 {
			t.Errorf("v0.3 %q: %q, want %q (the same table as v0.2)", c.diffs, got, c.v2)
		}
	}
}

// Actions naming one op: gitops/resync allows the resync and nothing else; revert and fix keep their meaning.
func TestAllowOps(t *testing.T) {
	p := &decide.AllowPolicy{Rules: []decide.AllowRule{{Where: "admission", Actions: []string{}}}, Default: []string{decide.ActionRevert, "gitops/resync"}}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	keep := func(op string) Input {
		return Input{Category: "config_drift", Axes: decide.Axes{Where: decide.Resources, Origin: decide.OutOfBand}, Allow: p,
			Fix: &contract.FixSpec{Plugin: "gitops", Op: op}}
	}
	if d := Decide(keep("resync")); d.Kind != decide.Keep {
		t.Errorf("resync: %+v", d)
	}
	if d := Decide(keep("set-resources")); d.Kind != decide.ReportOnly || !strings.Contains(d.Policy, "fix (gitops/set-resources)") {
		t.Errorf("set-resources: %+v", d)
	}
	if d := Decide(Input{Category: "runtime_config_value", Axes: decide.Axes{Where: decide.RuntimeConfig, Origin: decide.GitopsChange}, Facts: repoYes, Allow: p}); d.Kind != decide.Revert {
		t.Errorf("revert: %+v", d)
	}
	// gitops/revert-change is the revert's op
	q := &decide.AllowPolicy{Default: []string{"gitops/revert-change"}}
	if d := Decide(Input{Category: "runtime_config_value", Axes: decide.Axes{Where: decide.RuntimeConfig, Origin: decide.GitopsChange}, Facts: repoYes, Allow: q}); d.Kind != decide.Revert {
		t.Errorf("revert by op: %+v", d)
	}
	for _, bad := range []*decide.AllowPolicy{
		{Default: []string{"gitops/"}}, {Default: []string{"/resync"}}, {Default: []string{"gitops/Resync"}},
		{Mitigations: []string{"rollback"}}, {Rules: []decide.AllowRule{{Where: "cluster", Actions: []string{}}}},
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
	var off *decide.AllowPolicy
	d := diag("rule", "probe_misconfiguration", "probe", "set-probe", "rollback")
	if a, b := off.Final(d); a != "" || b != "" || d.Fix == nil || d.Mitigation.ReportOnly {
		t.Errorf("off: %+v", d)
	}
	p := &decide.AllowPolicy{Default: []string{decide.ActionRevert, "gitops/resync"}}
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
	p = &decide.AllowPolicy{MinConfidence: 0.95}
	if a, _ := p.Final(diag("ai", "config_drift", "resources", "resync", "")); a == "" {
		t.Error("AI below threshold")
	}
	if a, _ := p.Final(diag("rule", "config_drift", "resources", "resync", "")); a != "" {
		t.Error("a rule is not held to the threshold")
	}
}
