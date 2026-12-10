package decide

import (
	"reflect"
	"testing"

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
		if got := Expected(TierDefault, c.a, true); got != c.pr {
			t.Errorf("Expected(%+v, pr) = %s, want %s", c.a, got, c.pr)
		}
		if got := Expected(TierDefault, c.a, false); got != c.sg {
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
		want      Axes
		source    string
		unver     bool
	}{
		{"commit fields fit the place", "crash_loop_bad_config", "runtime_config", "out_of_band", repo("containers[worker].env[TX_TIMEOUT]"), Axes{RuntimeConfig, GitopsChange}, SourceRepo, false},
		{"commit only scaled, the fault is a credential", "auth_credential_failure", "credentials", "out_of_band", repo("replicas"), Axes{Credentials, OutOfBand}, SourceModel, true},
		{"commit cannot cause a database fault", "db_internal", "db_internal", "out_of_band", repo("containers[w].env[X]"), Axes{DBInternal, OutOfBand}, SourceModel, false},
		{"commit cannot cause a database fault: model says gitops", "db_internal", "db_internal", "gitops_change", repo("containers[w].env[X]"), Axes{DBInternal, UnknownO}, SourceFacts, false},
		{"image place, commit changed the image", "image_config_error", "image", "", repo("containers[api].image"), Axes{Image, GitopsChange}, SourceRepo, false},
		{"resources place, commit changed the image only", "resource_limit_misconfiguration", "resources", "gitops_change", repo("containers[api].image"), Axes{Resources, UnknownO}, SourceFacts, false},
		{"no paths recorded: the commit counts as before", "resource_limit_misconfiguration", "resources", "", repo(), Axes{Resources, GitopsChange}, SourceRepo, false},
		{"a whole container added fits everything", "resource_limit_misconfiguration", "resources", "", repo("containers[sidecar]"), Axes{Resources, GitopsChange}, SourceRepo, false},
		{"a place without a surface", "hotspot", "load_imbalance", "", repo("containers[w].image"), Axes{LoadImbalance, GitopsChange}, SourceRepo, false},
		{"pods changed in place: not a rollout of the repository", "bad_deployment", "image", "gitops_change", Facts{Rollout: true, Repo: RepoYes, PodMutated: true}, Axes{Image, UnknownO}, SourceFacts, false},
		{"pods changed in place: the model's external stands", "dependency_failure", "dependency", "external", Facts{Rollout: true, Repo: RepoYes, PodMutated: true}, Axes{Dependency, External}, SourceModel, false},
		{"drift on the target outranks the commit", "crash_loop_bad_config", "image", "gitops_change", Facts{Rollout: true, Repo: RepoYes, Drift: true, DriftOnTarget: true}, Axes{Image, OutOfBand}, SourceDrift, false},
		{"drift of another object does not", "crash_loop_bad_config", "image", "", Facts{Rollout: true, Repo: RepoYes, Drift: true}, Axes{Image, GitopsChange}, SourceRepo, false},
		{"drift present: out_of_band is confirmed, not unverified", "crash_loop_bad_config", "runtime_config", "out_of_band", Facts{Drift: true, DriftOnTarget: true}, Axes{RuntimeConfig, OutOfBand}, SourceModel, false},
		{"fields the drift check does not compare: kept, unverified", "crash_loop_bad_config", "runtime_config", "out_of_band", Facts{}, Axes{RuntimeConfig, OutOfBand}, SourceModel, true},
		{"a field it compares: no drift, no out_of_band", "resource_limit_misconfiguration", "resources", "out_of_band", Facts{}, Axes{Resources, UnknownO}, SourceFacts, false},
		{"the category's origin", "config_drift", "probe", "", Facts{Drift: true, DriftOnTarget: true}, Axes{Probe, OutOfBand}, SourceCategory, false},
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
		{"containers[web].env[WORK_TIME]", fixSurface[RuntimeConfig], true},
		{"containers[web].env[WORK_TIME]", fixSurface[Resources], false},
		{"containers[web].resources.limits.cpu", fixSurface[Resources], true},
		{"containers[web].livenessProbe.httpGet.path", fixSurface[Probe], true},
		{"volumes[tls]", fixSurface[StartupConfig], true},
		{"template.metadata.labels.app", fixSurface[Network], true},
		{"template.metadata.labels.app", fixSurface[Resources], false},
		{"replicas", fixSurface[Capacity], true},
		{"replicasets", fixSurface[Capacity], false},
		{"…", fixSurface[Probe], true},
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
		w    Where
		f    Facts
		want bool
	}{
		{"fields fit", RuntimeConfig, f("containers[api].env[X]", ""), true},
		{"fields do not fit", Resources, f("containers[api].env[X]", ""), false},
		{"another object changed with it", RuntimeConfig, f("containers[api].env[X]", "Secret/db"), false},
		{"image pull policy: no rollback, revert", Image, f("containers[api].imagePullPolicy", ""), true},
		{"image changed: the rollback mitigation's", Image, f("containers[api].image", ""), false},
		{"observability: a renamed port", Observability, f("containers[web].ports[metrics]", ""), true},
		{"scheduling: affinity", Scheduling, f("affinity", ""), true},
		{"capacity: replicas", Capacity, f("replicas", ""), true},
		{"a place without a surface", LoadImbalance, f("replicas", ""), false},
		{"no fields known: the usual places", Probe, Facts{}, true},
		{"no fields known: image is not one", Image, Facts{}, false},
		{"no fields known: observability is one", Observability, Facts{}, true},
		{"no fields known, commit is known, no image change: revert the image-place fault", Image, Facts{Repo: RepoYes}, true},
		{"no fields known, commit is known, image changed: the rollback's", Image, Facts{Repo: RepoYes, ImageChanged: true}, false},
		{"no fields known, commit unknown: image is not one", Image, Facts{Repo: RepoSilent}, false},
		{"no fields known: code never", Code, Facts{Repo: RepoYes}, false},
		{"no fields known: credentials never", Credentials, Facts{Repo: RepoYes}, false},
	} {
		if got := revertable(c.w, c.f); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	// credentials and network are a human's (policy), whatever the commit
	if d := Decide(Input{Category: "crash_loop_bad_config", Axes: Axes{Credentials, GitopsChange}}); d.Kind != ReportOnly {
		t.Errorf("credentials: %s", d.Kind)
	}
	d := Decide(Input{Category: "image_config_error", Axes: Axes{Image, GitopsChange}, Facts: f("containers[api].imagePullPolicy", "")})
	if d.Kind != Revert {
		t.Errorf("image pull policy: %s", d.Kind)
	}
	if Expected(TierDefault, Axes{Observability, GitopsChange}, true) != "pr" || Expected(TierDefault, Axes{Observability, NoChange}, true) != "report-only" {
		t.Error("Expected observability")
	}
}

func TestWhereOfDrift(t *testing.T) {
	for in, want := range map[string]Where{
		"replicas 0 (desired 2)":                                  Capacity,
		"container web image remedy-zoo/api:1 (desired web:1)":    Image,
		"container api limits.cpu 3m (desired 200m)":              Resources,
		"container api readinessProbe path /x (desired /healthz)": Probe,
		"container api env WORK_TIME (set out of band)":           RuntimeConfig,
		"nodeSelector a=b (not in the repository)":                Scheduling,
		"selector app=x (desired app=web)":                        Network,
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
		want Kind
	}{
		{"image pull policy only", Input{Category: "image_config_error", Axes: Axes{Image, GitopsChange}, Facts: facts("containers[api].imagePullPolicy", "")}, Revert},
		{"renamed metrics port", Input{Category: "observability_gap", Axes: Axes{Observability, GitopsChange}, Facts: facts("containers[web].ports[metrics],containers[web].ports[prom]", "")}, Revert},
		{"image pull policy, the commit also changed a Secret", Input{Category: "image_config_error", Axes: Axes{Image, GitopsChange}, Facts: facts("containers[api].imagePullPolicy", "Secret/db")}, Keep},
		{"image tag changed: the rollback mitigation", Input{Category: "image_config_error", Axes: Axes{Image, GitopsChange}, Facts: facts("containers[api].image", "")}, Keep},
		{"observability, origin not gitops", Input{Category: "observability_gap", Axes: Axes{Observability, OutOfBand}, Facts: facts("containers[web].ports[prom]", "")}, Keep},
		{"observability without any repository fact", Input{Category: "observability_gap", Axes: Axes{Observability, NoChange}}, Keep},
		{"image without any repository fact", Input{Category: "image_config_error", Axes: Axes{Image, NoChange}}, Keep},
		// the policy's human places stay reports, whatever the commit says
		{"network policy commit", Input{Category: "network_issue", Axes: Axes{Network, GitopsChange}, Facts: facts("ports[http]", "")}, ReportOnly},
		{"credentials commit", Input{Category: "crash_loop_bad_config", Axes: Axes{Credentials, GitopsChange}, Facts: facts("containers[api].env[X]", "")}, ReportOnly},
		{"database internals commit", Input{Category: "db_internal", Axes: Axes{DBInternal, GitopsChange}, Facts: facts("containers[api].env[X]", "")}, ReportOnly},
		{"dependency commit", Input{Category: "dependency_failure", Axes: Axes{Dependency, GitopsChange}, Facts: facts("containers[api].env[X]", "")}, ReportOnly},
		{"load imbalance commit", Input{Category: "load_imbalance", Axes: Axes{LoadImbalance, GitopsChange}, Facts: facts("replicas", "")}, ReportOnly},
		{"stray object commit", Input{Category: "stray_object", Axes: Axes{StrayObject, GitopsChange}, Facts: facts("replicas", "")}, ReportOnly},
	} {
		if got := Decide(c.in).Kind; got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	// no commit fields, the commit is known (the list was cut): image reverts unless the image changed
	known := Facts{Repo: RepoYes, Rollout: true}
	if got := Decide(Input{Category: "image_config_error", Axes: Axes{Image, GitopsChange}, Facts: known}).Kind; got != Revert {
		t.Errorf("image, commit known, no fields: %s", got)
	}
	known.ImageChanged = true
	if got := Decide(Input{Category: "image_config_error", Axes: Axes{Image, GitopsChange}, Facts: known}).Kind; got != Keep {
		t.Errorf("image, commit known, image changed: %s", got)
	}
}
