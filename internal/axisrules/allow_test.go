package axisrules

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/decide"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// repoYes: a single-workload commit of an env field and the rollout after it (a revert is the decision).
var repoYes = Facts{Rollout: true, Repo: RepoYes, CommitPaths: []string{"containers[worker].envFrom"}}

func conf(v float64) *float64 { return &v }

// Without an allow-list Decide is what it was: the confidence (now passed) and needs_human change nothing.
func TestDecideAllowOff(t *testing.T) {
	fix := &contract.FixSpec{Plugin: "gitops", Op: "set-probe", NeedsHuman: []string{"path"}}
	for _, in := range []Input{
		{Category: "runtime_config_value", Axes: decide.Axes{Where: decide.RuntimeConfig, Origin: decide.GitopsChange}, Facts: repoYes},
		{Category: "runtime_config_value", Axes: decide.Axes{Where: decide.RuntimeConfig, Origin: decide.GitopsChange}, Facts: repoYes, Confidence: conf(0.1)},
		{Category: "probe_misconfiguration", Axes: decide.Axes{Where: decide.Probe, Origin: decide.NoChange}, Fix: fix, Template: true, Confidence: conf(0.1)},
		{Category: "dependency_failure", Axes: decide.Axes{Where: decide.Dependency}},
	} {
		base := in
		base.Confidence = nil
		if got, want := Decide(in), decideAxes(base); got.Kind != want.Kind || (got.Fix == nil) != (want.Fix == nil) || got.Policy != "" {
			t.Errorf("%+v: %+v, want %+v", in, got, want)
		}
	}
	if d := Decide(Input{Category: "runtime_config_value", Axes: decide.Axes{Where: decide.RuntimeConfig, Origin: decide.GitopsChange}, Facts: repoYes, Confidence: conf(0.1)}); d.Kind != decide.Revert {
		t.Errorf("off: the revert must stand, got %+v", d)
	}
}

func TestDecideAllow(t *testing.T) {
	revertIn := func(p *decide.AllowPolicy, c *float64) Input {
		return Input{Category: "runtime_config_value", Axes: decide.Axes{Where: decide.RuntimeConfig, Origin: decide.GitopsChange}, Facts: repoYes, Allow: p, Confidence: c}
	}
	fixIn := func(p *decide.AllowPolicy, nh []string) Input {
		return Input{Category: "probe_misconfiguration", Axes: decide.Axes{Where: decide.Probe, Origin: decide.NoChange}, Allow: p, Confidence: conf(0.9),
			Fix: &contract.FixSpec{Plugin: "gitops", Op: "set-probe", NeedsHuman: nh}, Template: true}
	}
	for _, c := range []struct {
		name string
		in   Input
		want decide.Kind
		why  string
	}{
		{"empty policy allows everything", revertIn(&decide.AllowPolicy{}, conf(0.5)), decide.Revert, ""},
		{"where runtime_config: report only", revertIn(&decide.AllowPolicy{Rules: []decide.AllowRule{{Where: "runtime_config"}}}, conf(0.95)), decide.ReportOnly, "rules[0]"},
		{"category rule allows the revert", revertIn(&decide.AllowPolicy{Rules: []decide.AllowRule{{Category: "runtime_config_value", Actions: []string{decide.ActionRevert}}}}, conf(0.95)), decide.Revert, ""},
		{"first match decides", revertIn(&decide.AllowPolicy{Rules: []decide.AllowRule{{Where: "runtime_config", Actions: []string{decide.ActionFix}}, {Category: "runtime_config_value", Actions: []string{decide.ActionRevert}}}}, conf(0.95)), decide.ReportOnly, "rules[0]"},
		{"no rule matches: default", revertIn(&decide.AllowPolicy{Rules: []decide.AllowRule{{Where: "probe"}}, Default: []string{decide.ActionFix}}, conf(0.95)), decide.ReportOnly, "default"},
		{"confidence below the threshold", revertIn(&decide.AllowPolicy{MinConfidence: 0.8}, conf(0.5)), decide.ReportOnly, "confidence 0.50"},
		{"confidence at the threshold", revertIn(&decide.AllowPolicy{MinConfidence: 0.8}, conf(0.8)), decide.Revert, ""},
		{"no confidence (a rule): no threshold", revertIn(&decide.AllowPolicy{MinConfidence: 0.8}, nil), decide.Revert, ""},
		{"a fix with needs_human", fixIn(&decide.AllowPolicy{NeedsHuman: true}, []string{"path"}), decide.ReportOnly, "human must fill"},
		{"a fix without needs_human", fixIn(&decide.AllowPolicy{NeedsHuman: true}, nil), decide.Keep, ""},
		{"fix not allowed for probe", fixIn(&decide.AllowPolicy{Rules: []decide.AllowRule{{Where: "probe", Actions: []string{decide.ActionRevert}}}}, nil), decide.ReportOnly, "action fix"},
	} {
		d := Decide(c.in)
		if d.Kind != c.want || !strings.Contains(d.Policy, c.why) || (c.want != decide.ReportOnly && d.Policy != "") {
			t.Errorf("%s: %+v, want %s / %q", c.name, d, c.want, c.why)
		}
		if d.Kind == decide.ReportOnly && d.Fix != nil {
			t.Errorf("%s: report-only with a fix", c.name)
		}
	}
	// decisions without an action are not touched (report-only for a human cause, keep without a fix)
	p := &decide.AllowPolicy{Default: []string{}, MinConfidence: 0.99}
	if d := Decide(Input{Category: "dependency_failure", Axes: decide.Axes{Where: decide.Dependency}, Allow: p, Confidence: conf(0.1)}); d.Kind != decide.ReportOnly || d.Policy != "" {
		t.Errorf("human cause: %+v", d)
	}
	if d := Decide(Input{Category: "runtime_config_value", Axes: decide.Axes{Where: decide.RuntimeConfig, Origin: decide.UnknownO}, Allow: p, Confidence: conf(0.1)}); d.Kind != decide.Keep || d.Policy != "" {
		t.Errorf("keep without a fix: %+v", d)
	}
}

func TestAllowValidate(t *testing.T) {
	var nilp *decide.AllowPolicy
	for _, c := range []struct {
		p  *decide.AllowPolicy
		ok bool
	}{
		{nilp, true},
		{&decide.AllowPolicy{}, true},
		{&decide.AllowPolicy{MinConfidence: 1.5}, false},
		{&decide.AllowPolicy{Rules: []decide.AllowRule{{Where: "nowhere"}}}, false},
		{&decide.AllowPolicy{Rules: []decide.AllowRule{{Actions: []string{decide.ActionFix}}}}, false},
		{&decide.AllowPolicy{Rules: []decide.AllowRule{{Where: "runtime_config", Actions: []string{"merge"}}}}, false},
		{&decide.AllowPolicy{Default: []string{"rollback"}}, false},
		{&decide.AllowPolicy{MinConfidence: 0.8, Rules: []decide.AllowRule{{Category: "x", Where: "probe", Actions: []string{decide.ActionFix, decide.ActionRevert}}}, Default: []string{}}, true},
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
		want         decide.Origin
		source       string
		refs         bool
	}{
		{"-", "gitops_change", decide.GitopsChange, SourceRepo, false},
		{"-", "out_of_band", decide.GitopsChange, SourceRepo, false},
		{"0", "out_of_band", decide.GitopsChange, SourceRepo, false},
		{"1", "gitops_change", decide.UnknownO, SourceFacts, true},
		{"1", "out_of_band", decide.UnknownO, SourceFacts, true},
		{"?", "gitops_change", decide.UnknownO, SourceFacts, true},
		{"?", "", decide.UnknownO, SourceFacts, true},
	} {
		f := FactsOfTarget("worker", with(c.label))
		r := ResolveFull("runtime_config_value", "runtime_config", c.model, f)
		if r.Origin != c.want || r.Source != c.source || r.ConfigRefs != c.refs {
			t.Errorf("label %s model %q: %+v", c.label, c.model, r)
		}
		d := Decide(Input{Category: "runtime_config_value", Axes: r.Axes, Facts: f})
		if (d.Kind == decide.Revert) != (c.want == decide.GitopsChange) {
			t.Errorf("label %s model %q: decide %s", c.label, c.model, d.Kind)
		}
	}
	// drift on the target still comes first
	l := with("1")
	l[labelDrift], l[labelDriftObjects] = "1", "Deployment/worker"
	if r := ResolveFull("runtime_config_value", "runtime_config", "gitops_change", FactsOfTarget("worker", l)); r.Origin != decide.OutOfBand {
		t.Errorf("drift: %+v", r)
	}
}
