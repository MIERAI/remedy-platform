package decide

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// repoYes: a single-workload commit of an env field and the rollout after it (a revert is the decision).
var repoYes = Facts{Rollout: true, Repo: RepoYes, CommitPaths: []string{"containers[worker].envFrom"}}

func conf(v float64) *float64 { return &v }

// Without an allow-list Decide is what it was: the confidence (now passed) and needs_human change nothing.
func TestDecideAllowOff(t *testing.T) {
	fix := &contract.FixSpec{Plugin: "gitops", Op: "set-probe", NeedsHuman: []string{"path"}}
	for _, in := range []Input{
		{Category: "runtime_config_value", Axes: Axes{Where: RuntimeConfig, Origin: GitopsChange}, Facts: repoYes},
		{Category: "runtime_config_value", Axes: Axes{Where: RuntimeConfig, Origin: GitopsChange}, Facts: repoYes, Confidence: conf(0.1)},
		{Category: "probe_misconfiguration", Axes: Axes{Where: Probe, Origin: NoChange}, Fix: fix, Template: true, Confidence: conf(0.1)},
		{Category: "dependency_failure", Axes: Axes{Where: Dependency}},
	} {
		base := in
		base.Confidence = nil
		if got, want := Decide(in), decideAxes(base); got.Kind != want.Kind || (got.Fix == nil) != (want.Fix == nil) || got.Policy != "" {
			t.Errorf("%+v: %+v, want %+v", in, got, want)
		}
	}
	if d := Decide(Input{Category: "runtime_config_value", Axes: Axes{Where: RuntimeConfig, Origin: GitopsChange}, Facts: repoYes, Confidence: conf(0.1)}); d.Kind != Revert {
		t.Errorf("off: the revert must stand, got %+v", d)
	}
}

func TestDecideAllow(t *testing.T) {
	revertIn := func(p *AllowPolicy, c *float64) Input {
		return Input{Category: "runtime_config_value", Axes: Axes{Where: RuntimeConfig, Origin: GitopsChange}, Facts: repoYes, Allow: p, Confidence: c}
	}
	fixIn := func(p *AllowPolicy, nh []string) Input {
		return Input{Category: "probe_misconfiguration", Axes: Axes{Where: Probe, Origin: NoChange}, Allow: p, Confidence: conf(0.9),
			Fix: &contract.FixSpec{Plugin: "gitops", Op: "set-probe", NeedsHuman: nh}, Template: true}
	}
	for _, c := range []struct {
		name string
		in   Input
		want Kind
		why  string
	}{
		{"empty policy allows everything", revertIn(&AllowPolicy{}, conf(0.5)), Revert, ""},
		{"where runtime_config: report only", revertIn(&AllowPolicy{Rules: []AllowRule{{Where: "runtime_config"}}}, conf(0.95)), ReportOnly, "rules[0]"},
		{"category rule allows the revert", revertIn(&AllowPolicy{Rules: []AllowRule{{Category: "runtime_config_value", Actions: []string{ActionRevert}}}}, conf(0.95)), Revert, ""},
		{"first match decides", revertIn(&AllowPolicy{Rules: []AllowRule{{Where: "runtime_config", Actions: []string{ActionFix}}, {Category: "runtime_config_value", Actions: []string{ActionRevert}}}}, conf(0.95)), ReportOnly, "rules[0]"},
		{"no rule matches: default", revertIn(&AllowPolicy{Rules: []AllowRule{{Where: "probe"}}, Default: []string{ActionFix}}, conf(0.95)), ReportOnly, "default"},
		{"confidence below the threshold", revertIn(&AllowPolicy{MinConfidence: 0.8}, conf(0.5)), ReportOnly, "confidence 0.50"},
		{"confidence at the threshold", revertIn(&AllowPolicy{MinConfidence: 0.8}, conf(0.8)), Revert, ""},
		{"no confidence (a rule): no threshold", revertIn(&AllowPolicy{MinConfidence: 0.8}, nil), Revert, ""},
		{"a fix with needs_human", fixIn(&AllowPolicy{NeedsHuman: true}, []string{"path"}), ReportOnly, "human must fill"},
		{"a fix without needs_human", fixIn(&AllowPolicy{NeedsHuman: true}, nil), Keep, ""},
		{"fix not allowed for probe", fixIn(&AllowPolicy{Rules: []AllowRule{{Where: "probe", Actions: []string{ActionRevert}}}}, nil), ReportOnly, "action fix"},
	} {
		d := Decide(c.in)
		if d.Kind != c.want || !strings.Contains(d.Policy, c.why) || (c.want != ReportOnly && d.Policy != "") {
			t.Errorf("%s: %+v, want %s / %q", c.name, d, c.want, c.why)
		}
		if d.Kind == ReportOnly && d.Fix != nil {
			t.Errorf("%s: report-only with a fix", c.name)
		}
	}
	// decisions without an action are not touched (report-only for a human cause, keep without a fix)
	p := &AllowPolicy{Default: []string{}, MinConfidence: 0.99}
	if d := Decide(Input{Category: "dependency_failure", Axes: Axes{Where: Dependency}, Allow: p, Confidence: conf(0.1)}); d.Kind != ReportOnly || d.Policy != "" {
		t.Errorf("human cause: %+v", d)
	}
	if d := Decide(Input{Category: "runtime_config_value", Axes: Axes{Where: RuntimeConfig, Origin: UnknownO}, Allow: p, Confidence: conf(0.1)}); d.Kind != Keep || d.Policy != "" {
		t.Errorf("keep without a fix: %+v", d)
	}
}

func TestAllowValidate(t *testing.T) {
	var nilp *AllowPolicy
	for _, c := range []struct {
		p  *AllowPolicy
		ok bool
	}{
		{nilp, true},
		{&AllowPolicy{}, true},
		{&AllowPolicy{MinConfidence: 1.5}, false},
		{&AllowPolicy{Rules: []AllowRule{{Where: "nowhere"}}}, false},
		{&AllowPolicy{Rules: []AllowRule{{Actions: []string{ActionFix}}}}, false},
		{&AllowPolicy{Rules: []AllowRule{{Where: "runtime_config", Actions: []string{"merge"}}}}, false},
		{&AllowPolicy{Default: []string{"rollback"}}, false},
		{&AllowPolicy{MinConfidence: 0.8, Rules: []AllowRule{{Category: "x", Where: "probe", Actions: []string{ActionFix, ActionRevert}}}, Default: []string{}}, true},
	} {
		if err := c.p.Validate(); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c.p, err)
		}
	}
}

// The referenced-configuration check: without its label the repository finding sets gitops_change as before; with
// it, anything but "0" (none written after the commit) makes the origin unknown, whatever the model said, and Decide
// does not revert.
func TestResolveConfigRefs(t *testing.T) {
	base := map[string]string{contract.LabelChange: "restart", contract.LabelChangeGitops: "1", contract.LabelRepoCommitPaths: "containers[worker].envFrom"}
	with := func(v string) map[string]string {
		l := map[string]string{}
		for k, x := range base {
			l[k] = x
		}
		if v != "-" {
			l[labelConfigRefsChanged] = v
		}
		return l
	}
	for _, c := range []struct {
		label, model string
		want         Origin
		source       string
		refs         bool
	}{
		{"-", "gitops_change", GitopsChange, SourceRepo, false},
		{"-", "out_of_band", GitopsChange, SourceRepo, false},
		{"0", "out_of_band", GitopsChange, SourceRepo, false},
		{"1", "gitops_change", UnknownO, SourceFacts, true},
		{"1", "out_of_band", UnknownO, SourceFacts, true},
		{"?", "gitops_change", UnknownO, SourceFacts, true},
		{"?", "", UnknownO, SourceFacts, true},
	} {
		f := FactsOfTarget("worker", with(c.label))
		r := ResolveFull("runtime_config_value", "runtime_config", c.model, f)
		if r.Origin != c.want || r.Source != c.source || r.ConfigRefs != c.refs {
			t.Errorf("label %s model %q: %+v", c.label, c.model, r)
		}
		d := Decide(Input{Category: "runtime_config_value", Axes: r.Axes, Facts: f})
		if (d.Kind == Revert) != (c.want == GitopsChange) {
			t.Errorf("label %s model %q: decide %s", c.label, c.model, d.Kind)
		}
	}
	// drift on the target still comes first
	l := with("1")
	l[labelDrift], l[labelDriftObjects] = "1", "Deployment/worker"
	if r := ResolveFull("runtime_config_value", "runtime_config", "gitops_change", FactsOfTarget("worker", l)); r.Origin != OutOfBand {
		t.Errorf("drift: %+v", r)
	}
}
