package decide

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestFactsOf(t *testing.T) {
	for _, c := range []struct {
		l    map[string]string
		want Facts
	}{
		{nil, Facts{}},
		{map[string]string{contract.LabelChange: "image"}, Facts{Rollout: true}},
		{map[string]string{contract.LabelChange: "restart", labelDrift: "1"}, Facts{Rollout: true, Drift: true}},
		{map[string]string{contract.LabelChange: "none", labelDrift: "0"}, Facts{}},
		{map[string]string{labelDrift: "2"}, Facts{Drift: true}},
		{map[string]string{contract.LabelChange: "restart", contract.LabelChangeGitops: "1"}, Facts{Rollout: true, Repo: RepoYes}},
		{map[string]string{contract.LabelChangeGitops: "0"}, Facts{Repo: RepoNo}},
		{map[string]string{contract.LabelChangeGitops: ""}, Facts{}},
	} {
		if got := FactsOf(c.l); got != c.want {
			t.Errorf("FactsOf(%v) = %+v, want %+v", c.l, got, c.want)
		}
	}
}

func TestResolve(t *testing.T) {
	roll, drift, none := Facts{Rollout: true}, Facts{Drift: true}, Facts{}
	repoYes := Facts{Rollout: true, Repo: RepoYes}
	repoNo := Facts{Rollout: true, Repo: RepoNo}
	repoNoDrift := Facts{Rollout: true, Drift: true, Repo: RepoNo}
	for _, c := range []struct {
		cat, w, o string
		f         Facts
		want      Axes
		note      bool
	}{
		{"crash_loop_bad_config", "runtime_config", "gitops_change", roll, Axes{RuntimeConfig, GitopsChange}, false},
		{"crash_loop_bad_config", "runtime_config", "gitops_change", none, Axes{RuntimeConfig, UnknownO}, true},
		{"crash_loop_bad_config", "", "", roll, Axes{StartupConfig, UnknownO}, false},           // category's where; no origin given
		{"crash_loop_bad_config", "bogus", "bogus", roll, Axes{StartupConfig, UnknownO}, false}, // invalid values ignored
		{"config_drift", "probe", "", drift, Axes{Probe, OutOfBand}, false},                     // category implies out_of_band
		{"config_drift", "probe", "", none, Axes{Probe, UnknownO}, true},
		{"bad_deployment", "", "", roll, Axes{Code, GitopsChange}, false},
		{"db_internal", "", "out_of_band", none, Axes{DBInternal, OutOfBand}, false}, // drift check cannot see inside the DB
		{"stray_object", "", "", none, Axes{StrayObject, OutOfBand}, false},
		{"traffic_spike", "", "", none, Axes{Capacity, External}, false},
		{"unknown", "", "no_change", none, Axes{"", NoChange}, false},
		// the repository shows the change: the platform's origin, whatever the model said
		{"crash_loop_bad_config", "startup_config", "out_of_band", repoYes, Axes{StartupConfig, GitopsChange}, true},
		{"crash_loop_bad_config", "startup_config", "no_change", repoYes, Axes{StartupConfig, GitopsChange}, true},
		{"runtime_config_value", "", "", repoYes, Axes{RuntimeConfig, GitopsChange}, false},
		{"crash_loop_bad_config", "startup_config", "gitops_change", repoYes, Axes{StartupConfig, GitopsChange}, false},
		{"recovered", "", "no_change", repoYes, Axes{NotAFault, NoChange}, false}, // not a fault: no origin to set
		// the repository was looked at and shows no such change: the model cannot raise it to gitops_change
		{"crash_loop_bad_config", "startup_config", "gitops_change", repoNo, Axes{StartupConfig, UnknownO}, true},
		{"config_regression", "runtime_config", "", repoNo, Axes{RuntimeConfig, UnknownO}, true}, // category implies it
		{"config_drift", "probe", "out_of_band", repoNoDrift, Axes{Probe, OutOfBand}, false},     // other origins still the model's
		{"crash_loop_bad_config", "startup_config", "no_change", repoNo, Axes{StartupConfig, NoChange}, false},
	} {
		got, note := Resolve(c.cat, c.w, c.o, c.f)
		if got != c.want || (note != "") != c.note {
			t.Errorf("Resolve(%s,%q,%q,%+v) = %+v %q, want %+v note=%v", c.cat, c.w, c.o, c.f, got, note, c.want, c.note)
		}
	}
}

func TestDecide(t *testing.T) {
	tpl := &contract.FixSpec{Plugin: "gitops", Op: "set-resources"}
	for _, c := range []struct {
		name string
		in   Input
		want Kind
	}{
		{"manual stays", Input{Category: "auth_credential_failure", Axes: Axes{Credentials, GitopsChange}}, Keep},
		{"not a fault", Input{Category: "recovered", Axes: Axes{NotAFault, ""}}, Keep},
		{"dependency reported", Input{Category: "dependency_failure", Axes: Axes{Dependency, UnknownO}}, ReportOnly},
		{"network reported", Input{Category: "network_issue", Axes: Axes{Network, External}}, ReportOnly},
		{"db reported", Input{Category: "db_latency", Axes: Axes{DBInternal, OutOfBand}}, ReportOnly},
		{"stray reported", Input{Category: "stray_object", Axes: Axes{StrayObject, OutOfBand}}, ReportOnly},
		{"imbalance reported even with a template", Input{Category: "traffic_spike", Axes: Axes{LoadImbalance, External}, Fix: tpl, Template: true}, ReportOnly},
		{"runtime config via git", Input{Category: "runtime_config_value", Axes: Axes{RuntimeConfig, GitopsChange}}, Revert},
		{"a proposed template stands over a revert", Input{Category: "resource_limit_misconfiguration", Axes: Axes{Resources, GitopsChange}, Fix: tpl, Template: true}, Keep},
		{"revert replaces a suggested template", Input{Category: "resource_limit_misconfiguration", Axes: Axes{Resources, GitopsChange}, Fix: tpl, Template: true, Mode: TemplateSuggest}, Revert},
		{"out of band keeps resync", Input{Category: "config_drift", Axes: Axes{Probe, OutOfBand}}, Keep},
		{"image via git keeps rollback", Input{Category: "image_config_error", Axes: Axes{Image, GitopsChange}}, Keep},
		{"template pr", Input{Category: "resource_limit_misconfiguration", Axes: Axes{Resources, NoChange}, Fix: tpl, Template: true}, Keep},
		{"template suggest", Input{Category: "resource_limit_misconfiguration", Axes: Axes{Resources, NoChange}, Fix: tpl, Template: true, Mode: TemplateSuggest}, Suggest},
		{"suggest needs a model-filled fix", Input{Category: "probe_misconfiguration", Axes: Axes{Probe, NoChange}, Fix: &contract.FixSpec{Plugin: "gitops", Op: "restore-probe"}, Mode: TemplateSuggest}, Keep},
	} {
		d := Decide(c.in)
		if d.Kind != c.want {
			t.Errorf("%s: %s, want %s", c.name, d.Kind, c.want)
		}
		if (d.Kind == Revert) != (d.Fix != nil) || d.Fix != nil && (d.Fix.Plugin != "gitops" || d.Fix.Op != OpRevertChange) {
			t.Errorf("%s: fix %+v", c.name, d.Fix)
		}
	}
	if !ValidTemplateMode("") || !ValidTemplateMode("suggest") || ValidTemplateMode("maybe") {
		t.Error("ValidTemplateMode")
	}
}

func TestExpected(t *testing.T) {
	for _, c := range []struct {
		a      Axes
		pr, sg string
	}{
		{Axes{NotAFault, External}, "no-fix", "no-fix"},
		{Axes{DBInternal, OutOfBand}, "report-only", "report-only"},
		{Axes{StrayObject, OutOfBand}, "report-only", "report-only"},
		{Axes{RuntimeConfig, GitopsChange}, "pr", "pr"},
		{Axes{RuntimeConfig, NoChange}, "report-only", "report-only"},
		{Axes{Resources, OutOfBand}, "pr", "pr"},
		{Axes{Resources, NoChange}, "pr", "report-only"},
		{Axes{Image, GitopsChange}, "rollback", "rollback"},
		{Axes{Code, GitopsChange}, "rollback", "rollback"},
		{Axes{Code, NoChange}, "report-only", "report-only"},
		{Axes{Capacity, External}, "pr", "pr"},
		{Axes{LoadImbalance, GitopsChange}, "report-only", "report-only"},
		{Axes{Network, External}, "report-only", "report-only"},
	} {
		if got := Expected(c.a, true); got != c.pr {
			t.Errorf("Expected(%+v, pr) = %s, want %s", c.a, got, c.pr)
		}
		if got := Expected(c.a, false); got != c.sg {
			t.Errorf("Expected(%+v, suggest) = %s, want %s", c.a, got, c.sg)
		}
	}
}
