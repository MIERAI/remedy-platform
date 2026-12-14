package axisrules

import (
	"reflect"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/decide"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestFactsOf(t *testing.T) {
	for _, c := range []struct {
		l    map[string]string
		want Facts
	}{
		{nil, Facts{}},
		{map[string]string{contract.LabelChange: "image"}, Facts{Rollout: true, ImageChanged: true}},
		{map[string]string{contract.LabelChange: "restart", labelDrift: "1"}, Facts{Rollout: true, Drift: true, DriftOnTarget: true}},
		{map[string]string{contract.LabelChange: "none", labelDrift: "0"}, Facts{}},
		{map[string]string{labelDrift: "2"}, Facts{Drift: true, DriftOnTarget: true}},
		{map[string]string{contract.LabelChange: "restart", contract.LabelChangeGitops: "1"}, Facts{Rollout: true, Repo: RepoYes}},
		{map[string]string{contract.LabelChangeGitops: "0"}, Facts{Repo: RepoNo}},
		{map[string]string{contract.LabelChangeGitops: ""}, Facts{}},
	} {
		if got := FactsOf(c.l); !reflect.DeepEqual(got, c.want) {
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
		want      decide.Axes
		note      bool
	}{
		{"crash_loop_bad_config", "runtime_config", "gitops_change", roll, decide.Axes{Where: decide.RuntimeConfig, Origin: decide.GitopsChange}, false},
		{"crash_loop_bad_config", "runtime_config", "gitops_change", none, decide.Axes{Where: decide.RuntimeConfig, Origin: decide.UnknownO}, true},
		{"crash_loop_bad_config", "", "", roll, decide.Axes{Where: decide.StartupConfig, Origin: decide.UnknownO}, false},           // category's where; no origin given
		{"crash_loop_bad_config", "bogus", "bogus", roll, decide.Axes{Where: decide.StartupConfig, Origin: decide.UnknownO}, false}, // invalid values ignored
		{"config_drift", "probe", "", drift, decide.Axes{Where: decide.Probe, Origin: decide.OutOfBand}, false},                     // category implies out_of_band
		{"config_drift", "probe", "", none, decide.Axes{Where: decide.Probe, Origin: decide.UnknownO}, true},
		{"bad_deployment", "", "", roll, decide.Axes{Where: decide.Code, Origin: decide.GitopsChange}, false},
		{"db_internal", "", "out_of_band", none, decide.Axes{Where: decide.DBInternal, Origin: decide.OutOfBand}, false}, // drift check cannot see inside the DB
		{"stray_object", "", "", none, decide.Axes{Where: decide.StrayObject, Origin: decide.OutOfBand}, false},
		{"traffic_spike", "", "", none, decide.Axes{Where: decide.Capacity, Origin: decide.External}, false},
		{"unknown", "", "no_change", none, decide.Axes{Where: "", Origin: decide.NoChange}, false},
		// the repository shows the change: the platform's origin, whatever the model said
		{"crash_loop_bad_config", "startup_config", "out_of_band", repoYes, decide.Axes{Where: decide.StartupConfig, Origin: decide.GitopsChange}, true},
		{"crash_loop_bad_config", "startup_config", "no_change", repoYes, decide.Axes{Where: decide.StartupConfig, Origin: decide.GitopsChange}, true},
		{"runtime_config_value", "", "", repoYes, decide.Axes{Where: decide.RuntimeConfig, Origin: decide.GitopsChange}, false},
		{"crash_loop_bad_config", "startup_config", "gitops_change", repoYes, decide.Axes{Where: decide.StartupConfig, Origin: decide.GitopsChange}, false},
		{"recovered", "", "no_change", repoYes, decide.Axes{Where: decide.NotAFault, Origin: decide.NoChange}, false}, // not a fault: no origin to set
		// the repository was looked at and shows no such change: the model cannot raise it to gitops_change
		{"crash_loop_bad_config", "startup_config", "gitops_change", repoNo, decide.Axes{Where: decide.StartupConfig, Origin: decide.UnknownO}, true},
		{"config_regression", "runtime_config", "", repoNo, decide.Axes{Where: decide.RuntimeConfig, Origin: decide.UnknownO}, true}, // category implies it
		{"config_drift", "probe", "out_of_band", repoNoDrift, decide.Axes{Where: decide.Probe, Origin: decide.OutOfBand}, false},     // other origins still the model's
		{"crash_loop_bad_config", "startup_config", "no_change", repoNo, decide.Axes{Where: decide.StartupConfig, Origin: decide.NoChange}, false},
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
		want decide.Kind
	}{
		{"manual stays", Input{Category: "auth_credential_failure", Axes: decide.Axes{Where: decide.Credentials, Origin: decide.GitopsChange}}, decide.Keep},
		{"not a fault", Input{Category: "recovered", Axes: decide.Axes{Where: decide.NotAFault, Origin: ""}}, decide.Keep},
		{"dependency reported", Input{Category: "dependency_failure", Axes: decide.Axes{Where: decide.Dependency, Origin: decide.UnknownO}}, decide.ReportOnly},
		{"network reported", Input{Category: "network_issue", Axes: decide.Axes{Where: decide.Network, Origin: decide.External}}, decide.ReportOnly},
		{"db reported", Input{Category: "db_latency", Axes: decide.Axes{Where: decide.DBInternal, Origin: decide.OutOfBand}}, decide.ReportOnly},
		{"stray reported", Input{Category: "stray_object", Axes: decide.Axes{Where: decide.StrayObject, Origin: decide.OutOfBand}}, decide.ReportOnly},
		{"imbalance reported even with a template", Input{Category: "traffic_spike", Axes: decide.Axes{Where: decide.LoadImbalance, Origin: decide.External}, Fix: tpl, Template: true}, decide.ReportOnly},
		{"runtime config via git", Input{Category: "runtime_config_value", Axes: decide.Axes{Where: decide.RuntimeConfig, Origin: decide.GitopsChange}}, decide.Revert},
		{"a proposed template stands over a revert", Input{Category: "resource_limit_misconfiguration", Axes: decide.Axes{Where: decide.Resources, Origin: decide.GitopsChange}, Fix: tpl, Template: true}, decide.Keep},
		{"revert replaces a suggested template", Input{Category: "resource_limit_misconfiguration", Axes: decide.Axes{Where: decide.Resources, Origin: decide.GitopsChange}, Fix: tpl, Template: true, Mode: TemplateSuggest}, decide.Revert},
		{"out of band keeps resync", Input{Category: "config_drift", Axes: decide.Axes{Where: decide.Probe, Origin: decide.OutOfBand}}, decide.Keep},
		{"image via git keeps rollback", Input{Category: "image_config_error", Axes: decide.Axes{Where: decide.Image, Origin: decide.GitopsChange}}, decide.Keep},
		{"template pr", Input{Category: "resource_limit_misconfiguration", Axes: decide.Axes{Where: decide.Resources, Origin: decide.NoChange}, Fix: tpl, Template: true}, decide.Keep},
		{"template suggest", Input{Category: "resource_limit_misconfiguration", Axes: decide.Axes{Where: decide.Resources, Origin: decide.NoChange}, Fix: tpl, Template: true, Mode: TemplateSuggest}, decide.Suggest},
		{"suggest needs a model-filled fix", Input{Category: "probe_misconfiguration", Axes: decide.Axes{Where: decide.Probe, Origin: decide.NoChange}, Fix: &contract.FixSpec{Plugin: "gitops", Op: "restore-probe"}, Mode: TemplateSuggest}, decide.Keep},
	} {
		d := Decide(c.in)
		if d.Kind != c.want {
			t.Errorf("%s: %s, want %s", c.name, d.Kind, c.want)
		}
		if (d.Kind == decide.Revert) != (d.Fix != nil) || d.Fix != nil && (d.Fix.Plugin != "gitops" || d.Fix.Op != decide.OpRevertChange) {
			t.Errorf("%s: fix %+v", c.name, d.Fix)
		}
	}
	if !ValidTemplateMode("") || !ValidTemplateMode("suggest") || ValidTemplateMode("maybe") {
		t.Error("ValidTemplateMode")
	}
}

func TestExpected(t *testing.T) {
	for _, c := range []struct {
		a      decide.Axes
		pr, sg string
	}{
		{decide.Axes{Where: decide.NotAFault, Origin: decide.External}, "no-fix", "no-fix"},
		{decide.Axes{Where: decide.DBInternal, Origin: decide.OutOfBand}, "report-only", "report-only"},
		{decide.Axes{Where: decide.StrayObject, Origin: decide.OutOfBand}, "report-only", "report-only"},
		{decide.Axes{Where: decide.RuntimeConfig, Origin: decide.GitopsChange}, "pr", "pr"},
		{decide.Axes{Where: decide.RuntimeConfig, Origin: decide.NoChange}, "report-only", "report-only"},
		{decide.Axes{Where: decide.Resources, Origin: decide.OutOfBand}, "pr", "pr"},
		{decide.Axes{Where: decide.Resources, Origin: decide.NoChange}, "pr", "report-only"},
		{decide.Axes{Where: decide.Image, Origin: decide.GitopsChange}, "rollback", "rollback"},
		{decide.Axes{Where: decide.Code, Origin: decide.GitopsChange}, "rollback", "rollback"},
		{decide.Axes{Where: decide.Code, Origin: decide.NoChange}, "report-only", "report-only"},
		{decide.Axes{Where: decide.Capacity, Origin: decide.External}, "pr", "pr"},
		{decide.Axes{Where: decide.LoadImbalance, Origin: decide.GitopsChange}, "report-only", "report-only"},
		{decide.Axes{Where: decide.Network, Origin: decide.External}, "report-only", "report-only"},
	} {
		if got := Expected(decide.TierDefault, c.a, true); got != c.pr {
			t.Errorf("Expected(%+v, pr) = %s, want %s", c.a, got, c.pr)
		}
		if got := Expected(decide.TierDefault, c.a, false); got != c.sg {
			t.Errorf("Expected(%+v, suggest) = %s, want %s", c.a, got, c.sg)
		}
	}
}

func TestFactsOfTarget(t *testing.T) {
	l := map[string]string{labelDrift: "2", labelDriftObjects: "Deployment/web+Service/api", labelPodMutated: "1",
		contract.LabelRepoCommitPaths: "replicas,containers[web].image"}
	got := FactsOfTarget("web", l)
	if !got.Drift || !got.DriftOnTarget || !got.PodMutated || !reflect.DeepEqual(got.CommitPaths, []string{"replicas", "containers[web].image"}) {
		t.Errorf("%+v", got)
	}
	if got := FactsOfTarget("worker", l); !got.Drift || got.DriftOnTarget {
		t.Errorf("another workload's drift is not the target's: %+v", got)
	}
	// a cut list is not a list
	if got := FactsOfTarget("web", map[string]string{contract.LabelRepoCommitPaths: "replicas,…"}); got.CommitPaths != nil {
		t.Errorf("cut paths: %+v", got.CommitPaths)
	}
}

// The repository fact is causal: it does not override the model when the commit cannot be the cause, and a live
// difference of the target outranks it.
func TestResolveCausality(t *testing.T) {
	repo := func(paths ...string) Facts { return Facts{Rollout: true, Repo: RepoYes, CommitPaths: paths} }
	for _, c := range []struct {
		name      string
		cat, w, o string
		f         Facts
		want      decide.Axes
		source    string
		unver     bool
	}{
		{"commit fields fit the place", "crash_loop_bad_config", "runtime_config", "out_of_band", repo("containers[worker].env[TX_TIMEOUT]"), decide.Axes{Where: decide.RuntimeConfig, Origin: decide.GitopsChange}, SourceRepo, false},
		{"commit only scaled, the fault is a credential", "auth_credential_failure", "credentials", "out_of_band", repo("replicas"), decide.Axes{Where: decide.Credentials, Origin: decide.OutOfBand}, SourceModel, true},
		{"commit cannot cause a database fault", "db_internal", "db_internal", "out_of_band", repo("containers[w].env[X]"), decide.Axes{Where: decide.DBInternal, Origin: decide.OutOfBand}, SourceModel, false},
		{"commit cannot cause a database fault: model says gitops", "db_internal", "db_internal", "gitops_change", repo("containers[w].env[X]"), decide.Axes{Where: decide.DBInternal, Origin: decide.UnknownO}, SourceFacts, false},
		{"image place, commit changed the image", "image_config_error", "image", "", repo("containers[api].image"), decide.Axes{Where: decide.Image, Origin: decide.GitopsChange}, SourceRepo, false},
		{"resources place, commit changed the image only", "resource_limit_misconfiguration", "resources", "gitops_change", repo("containers[api].image"), decide.Axes{Where: decide.Resources, Origin: decide.UnknownO}, SourceFacts, false},
		{"no paths recorded: the commit counts as before", "resource_limit_misconfiguration", "resources", "", repo(), decide.Axes{Where: decide.Resources, Origin: decide.GitopsChange}, SourceRepo, false},
		{"a whole container added fits everything", "resource_limit_misconfiguration", "resources", "", repo("containers[sidecar]"), decide.Axes{Where: decide.Resources, Origin: decide.GitopsChange}, SourceRepo, false},
		{"a place without a surface", "hotspot", "load_imbalance", "", repo("containers[w].image"), decide.Axes{Where: decide.LoadImbalance, Origin: decide.GitopsChange}, SourceRepo, false},
		{"pods changed in place: not a rollout of the repository", "bad_deployment", "image", "gitops_change", Facts{Rollout: true, Repo: RepoYes, PodMutated: true}, decide.Axes{Where: decide.Image, Origin: decide.UnknownO}, SourceFacts, false},
		{"pods changed in place: the model's external stands", "dependency_failure", "dependency", "external", Facts{Rollout: true, Repo: RepoYes, PodMutated: true}, decide.Axes{Where: decide.Dependency, Origin: decide.External}, SourceModel, false},
		{"drift on the target outranks the commit", "crash_loop_bad_config", "image", "gitops_change", Facts{Rollout: true, Repo: RepoYes, Drift: true, DriftOnTarget: true}, decide.Axes{Where: decide.Image, Origin: decide.OutOfBand}, SourceDrift, false},
		{"drift of another object does not", "crash_loop_bad_config", "image", "", Facts{Rollout: true, Repo: RepoYes, Drift: true}, decide.Axes{Where: decide.Image, Origin: decide.GitopsChange}, SourceRepo, false},
		{"drift present: out_of_band is confirmed, not unverified", "crash_loop_bad_config", "runtime_config", "out_of_band", Facts{Drift: true, DriftOnTarget: true}, decide.Axes{Where: decide.RuntimeConfig, Origin: decide.OutOfBand}, SourceModel, false},
		{"fields the drift check does not compare: kept, unverified", "crash_loop_bad_config", "runtime_config", "out_of_band", Facts{}, decide.Axes{Where: decide.RuntimeConfig, Origin: decide.OutOfBand}, SourceModel, true},
		{"a field it compares: no drift, no out_of_band", "resource_limit_misconfiguration", "resources", "out_of_band", Facts{}, decide.Axes{Where: decide.Resources, Origin: decide.UnknownO}, SourceFacts, false},
		{"the category's origin", "config_drift", "probe", "", Facts{Drift: true, DriftOnTarget: true}, decide.Axes{Where: decide.Probe, Origin: decide.OutOfBand}, SourceCategory, false},
	} {
		r := ResolveFull(c.cat, c.w, c.o, c.f)
		if r.Axes != c.want || r.Source != c.source || r.Unverified != c.unver {
			t.Errorf("%s: %+v source %q unverified %v, want %+v %q %v (note %q)", c.name, r.Axes, r.Source, r.Unverified, c.want, c.source, c.unver, r.Note)
		}
	}
}

func TestPathFits(t *testing.T) {
	for _, c := range []struct {
		path    string
		surface []string
		want    bool
	}{
		{"containers[web].env[WORK_TIME]", fixSurface[decide.RuntimeConfig], true},
		{"containers[web].env[WORK_TIME]", fixSurface[decide.Resources], false},
		{"containers[web].resources.limits.cpu", fixSurface[decide.Resources], true},
		{"containers[web].livenessProbe.httpGet.path", fixSurface[decide.Probe], true},
		{"volumes[tls]", fixSurface[decide.StartupConfig], true},
		{"template.metadata.labels.app", fixSurface[decide.Network], true},
		{"template.metadata.labels.app", fixSurface[decide.Resources], false},
		{"replicas", fixSurface[decide.Capacity], true},
		{"replicasets", fixSurface[decide.Capacity], false},
		{"…", fixSurface[decide.Probe], true},
	} {
		if got := pathFits(c.path, c.surface); got != c.want {
			t.Errorf("pathFits(%q, %v) = %v", c.path, c.surface, got)
		}
	}
}

// FaultRelated: a field of any place's fix surface (the partial revert keeps only the others).
func TestFaultRelated(t *testing.T) {
	for path, want := range map[string]bool{
		"containers[api].env[TX_TIMEOUT]":              true,
		"containers[sidecar].resources.limits.memory":  true,
		"containers[api].readinessProbe.periodSeconds": true,
		"containers[api].startupProbe":                 true,
		"containers[api].image":                        true,
		"containers[api].imagePullPolicy":              true,
		"containers[api].volumeMounts[cache]":          true,
		"volumes[cache]":                               true,
		"nodeSelector.kubernetes.io/os":                true,
		"affinity":                                     true,
		"tolerations":                                  true,
		"replicas":                                     true,
		"template.metadata.annotations.x":              true,
		"containers[api].ports[metrics]":               true,
		"containers[sidecar]":                          true, // a whole container
		"…":                                            true,
		"(object)":                                     true,
		"metadata.annotations.team":                    false,
		"metadata.labels.tier":                         false,
		"strategy.rollingUpdate.maxSurge":              false,
		"minReadySeconds":                              false,
		"revisionHistoryLimit":                         false,
	} {
		if got := FaultRelated(path); got != want {
			t.Errorf("FaultRelated(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestRevertableBySurfaceNotByPlace(t *testing.T) {
	f := func(paths string, others string) Facts {
		l := map[string]string{contract.LabelRepoCommitPaths: paths, contract.LabelRepoCommitOthers: others}
		return FactsOfTarget("api", l)
	}
	for _, c := range []struct {
		name string
		w    decide.Where
		f    Facts
		want bool
	}{
		{"fields fit", decide.RuntimeConfig, f("containers[api].env[X]", ""), true},
		{"fields do not fit", decide.Resources, f("containers[api].env[X]", ""), false},
		{"another object changed with it", decide.RuntimeConfig, f("containers[api].env[X]", "Secret/db"), false},
		{"image pull policy: no rollback, revert", decide.Image, f("containers[api].imagePullPolicy", ""), true},
		{"image changed: the rollback mitigation's", decide.Image, f("containers[api].image", ""), false},
		{"observability: a renamed port", decide.Observability, f("containers[web].ports[metrics]", ""), true},
		{"scheduling: affinity", decide.Scheduling, f("affinity", ""), true},
		{"capacity: replicas", decide.Capacity, f("replicas", ""), true},
		{"a place without a surface", decide.LoadImbalance, f("replicas", ""), false},
		{"no fields known: the usual places", decide.Probe, Facts{}, true},
		{"no fields known: image is not one", decide.Image, Facts{}, false},
		{"no fields known: observability is one", decide.Observability, Facts{}, true},
		{"no fields known, commit is known, no image change: revert the image-place fault", decide.Image, Facts{Repo: RepoYes}, true},
		{"no fields known, commit is known, image changed: the rollback's", decide.Image, Facts{Repo: RepoYes, ImageChanged: true}, false},
		{"no fields known, commit unknown: image is not one", decide.Image, Facts{Repo: RepoSilent}, false},
		{"no fields known: code never", decide.Code, Facts{Repo: RepoYes}, false},
		{"no fields known: credentials never", decide.Credentials, Facts{Repo: RepoYes}, false},
	} {
		if got := revertable(c.w, c.f); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	// credentials and network are a human's (policy), whatever the commit
	if d := Decide(Input{Category: "crash_loop_bad_config", Axes: decide.Axes{Where: decide.Credentials, Origin: decide.GitopsChange}}); d.Kind != decide.ReportOnly {
		t.Errorf("credentials: %s", d.Kind)
	}
	d := Decide(Input{Category: "image_config_error", Axes: decide.Axes{Where: decide.Image, Origin: decide.GitopsChange}, Facts: f("containers[api].imagePullPolicy", "")})
	if d.Kind != decide.Revert {
		t.Errorf("image pull policy: %s", d.Kind)
	}
	if Expected(decide.TierDefault, decide.Axes{Where: decide.Observability, Origin: decide.GitopsChange}, true) != "pr" || Expected(decide.TierDefault, decide.Axes{Where: decide.Observability, Origin: decide.NoChange}, true) != "report-only" {
		t.Error("Expected observability")
	}
}

func TestWhereOfDrift(t *testing.T) {
	for in, want := range map[string]decide.Where{
		"replicas 0 (desired 2)":                                  decide.Capacity,
		"container web image remedy-zoo/api:1 (desired web:1)":    decide.Image,
		"container api limits.cpu 3m (desired 200m)":              decide.Resources,
		"container api readinessProbe path /x (desired /healthz)": decide.Probe,
		"container api env WORK_TIME (set out of band)":           decide.RuntimeConfig,
		"nodeSelector a=b (not in the repository)":                decide.Scheduling,
		"selector app=x (desired app=web)":                        decide.Network,
		"something else":                                          "",
		"":                                                        "",
	} {
		if got := WhereOfDrift(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// The places the v5 error analysis found without a candidate: image (a commit that only changed imagePullPolicy) and
// observability (a renamed port) are reverted when the commit is a single-workload change that came in through the
// repository; what the action policy keeps with a human, and every case without that repository fact, is unchanged.
func TestDecideRevertsImageAndObservabilityByTheCommit(t *testing.T) {
	facts := func(paths, others string) Facts {
		return FactsOfTarget("api", map[string]string{contract.LabelRepoCommitPaths: paths, contract.LabelRepoCommitOthers: others,
			contract.LabelChange: "restart", contract.LabelChangeGitops: "1"})
	}
	for _, c := range []struct {
		name string
		in   Input
		want decide.Kind
	}{
		{"image pull policy only", Input{Category: "image_config_error", Axes: decide.Axes{Where: decide.Image, Origin: decide.GitopsChange}, Facts: facts("containers[api].imagePullPolicy", "")}, decide.Revert},
		{"renamed metrics port", Input{Category: "observability_gap", Axes: decide.Axes{Where: decide.Observability, Origin: decide.GitopsChange}, Facts: facts("containers[web].ports[metrics],containers[web].ports[prom]", "")}, decide.Revert},
		{"image pull policy, the commit also changed a Secret", Input{Category: "image_config_error", Axes: decide.Axes{Where: decide.Image, Origin: decide.GitopsChange}, Facts: facts("containers[api].imagePullPolicy", "Secret/db")}, decide.Keep},
		{"image tag changed: the rollback mitigation", Input{Category: "image_config_error", Axes: decide.Axes{Where: decide.Image, Origin: decide.GitopsChange}, Facts: facts("containers[api].image", "")}, decide.Keep},
		{"observability, origin not gitops", Input{Category: "observability_gap", Axes: decide.Axes{Where: decide.Observability, Origin: decide.OutOfBand}, Facts: facts("containers[web].ports[prom]", "")}, decide.Keep},
		{"observability without any repository fact", Input{Category: "observability_gap", Axes: decide.Axes{Where: decide.Observability, Origin: decide.NoChange}}, decide.Keep},
		{"image without any repository fact", Input{Category: "image_config_error", Axes: decide.Axes{Where: decide.Image, Origin: decide.NoChange}}, decide.Keep},
		// the policy's human places stay reports, whatever the commit says
		{"network policy commit", Input{Category: "network_issue", Axes: decide.Axes{Where: decide.Network, Origin: decide.GitopsChange}, Facts: facts("ports[http]", "")}, decide.ReportOnly},
		{"credentials commit", Input{Category: "crash_loop_bad_config", Axes: decide.Axes{Where: decide.Credentials, Origin: decide.GitopsChange}, Facts: facts("containers[api].env[X]", "")}, decide.ReportOnly},
		{"database internals commit", Input{Category: "db_internal", Axes: decide.Axes{Where: decide.DBInternal, Origin: decide.GitopsChange}, Facts: facts("containers[api].env[X]", "")}, decide.ReportOnly},
		{"dependency commit", Input{Category: "dependency_failure", Axes: decide.Axes{Where: decide.Dependency, Origin: decide.GitopsChange}, Facts: facts("containers[api].env[X]", "")}, decide.ReportOnly},
		{"load imbalance commit", Input{Category: "load_imbalance", Axes: decide.Axes{Where: decide.LoadImbalance, Origin: decide.GitopsChange}, Facts: facts("replicas", "")}, decide.ReportOnly},
		{"stray object commit", Input{Category: "stray_object", Axes: decide.Axes{Where: decide.StrayObject, Origin: decide.GitopsChange}, Facts: facts("replicas", "")}, decide.ReportOnly},
	} {
		if got := Decide(c.in).Kind; got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	// no commit fields, the commit is known (the list was cut): image reverts unless the image changed
	known := Facts{Repo: RepoYes, Rollout: true}
	if got := Decide(Input{Category: "image_config_error", Axes: decide.Axes{Where: decide.Image, Origin: decide.GitopsChange}, Facts: known}).Kind; got != decide.Revert {
		t.Errorf("image, commit known, no fields: %s", got)
	}
	known.ImageChanged = true
	if got := Decide(Input{Category: "image_config_error", Axes: decide.Axes{Where: decide.Image, Origin: decide.GitopsChange}, Facts: known}).Kind; got != decide.Keep {
		t.Errorf("image, commit known, image changed: %s", got)
	}
}
