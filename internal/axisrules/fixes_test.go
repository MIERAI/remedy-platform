package axisrules

import (
	"reflect"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/decide"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

var fxOrigin = Fixes{Origin: true}

// Off is as before: facts read under the zero switches resolve and decide exactly as facts without them, over the
// whole category × where × origin × facts matrix the default-tier snapshot covers.
func TestFixesOffUnchanged(t *testing.T) {
	facts := []Facts{
		{},
		{Rollout: true, Repo: RepoYes, CommitPaths: []string{"schedulingGates", "strategy"}},
		{Rollout: true, Repo: RepoYes, ConfigRefs: ConfigRefsChanged},
		{Rollout: true, Repo: RepoYes, ConfigRefs: ConfigRefsChanged, CommitPaths: []string{"containers[api].env[X]"}},
		{Repo: RepoNo, Drift: true, DriftOnTarget: true},
	}
	for c := range Legacy {
		for _, w := range append(decide.Wheres, "") {
			for _, o := range append(decide.Origins, "") {
				for _, f := range facts {
					a, b := ResolveFull(c, string(w), string(o), f), ResolveFull(c, string(w), string(o), f.WithFixes(Fixes{}))
					if !reflect.DeepEqual(a, b) {
						t.Fatalf("%s %s %s %+v: %+v vs %+v", c, w, o, f, a, b)
					}
					in := Input{Category: c, Axes: a.Axes, Facts: f}
					in2 := in
					in2.Facts = f.WithFixes(Fixes{})
					if da, db := Decide(in), Decide(in2); !reflect.DeepEqual(da, db) {
						t.Fatalf("decide %s %+v: %+v vs %+v", c, a.Axes, da, db)
					}
				}
			}
		}
	}
	for _, w := range decide.Wheres {
		if !reflect.DeepEqual(FixSurface(w), FixSurfaceIn(Fixes{}, w)) {
			t.Errorf("surface %s", w)
		}
	}
}

// A commit that only changed fields the scheduler reads but the old surface did not list (a scheduling gate) explains a
// scheduling fault with the switch: gitops_change from the repository, and the revert. Without it the commit does not fit.
func TestFixesSchedulingSurface(t *testing.T) {
	f := FactsOf(map[string]string{contract.LabelChange: "rollout", contract.LabelChangeGitops: "1",
		contract.LabelRepoCommitPaths: "schedulingGates,strategy"})
	if !f.Rollout || f.ImageChanged {
		t.Fatalf("rollout label: %+v", f)
	}
	if r := ResolveFull("scheduling_failure", "scheduling", "gitops_change", f); r.Origin != decide.UnknownO {
		t.Fatalf("off: %+v", r)
	}
	r := ResolveFull("scheduling_failure", "scheduling", "gitops_change", f.WithFixes(fxOrigin))
	if r.Origin != decide.GitopsChange || r.Source != SourceRepo {
		t.Fatalf("on: %+v", r)
	}
	if d := Decide(Input{Category: "scheduling_failure", Axes: r.Axes, Facts: f.WithFixes(fxOrigin)}); d.Kind != decide.Revert {
		t.Fatalf("decide on: %+v", d)
	}
	for _, p := range []string{"nodeName", "priority", "preemptionPolicy", "runtimeClassName", "overhead", "resourceClaims", "schedulingGates"} {
		if !PathFits(p, FixSurfaceIn(fxOrigin, decide.Scheduling)) || PathFits(p, FixSurface(decide.Scheduling)) {
			t.Errorf("%s: on in the surface, off not", p)
		}
	}
	// negative: a commit that changed nothing the scheduler reads still does not explain a scheduling fault
	g := FactsOf(map[string]string{contract.LabelChange: "rollout", contract.LabelChangeGitops: "1", contract.LabelRepoCommitPaths: "strategy,containers[api].env[X]"})
	if r := ResolveFull("scheduling_failure", "scheduling", "gitops_change", g.WithFixes(fxOrigin)); r.Origin != decide.UnknownO {
		t.Fatalf("unrelated commit, on: %+v", r)
	}
}

// The referenced-configuration check: with the switch it decides only for a place a workload commit can explain.
func TestFixesConfigRefsOnlyWhereCommitFits(t *testing.T) {
	l := map[string]string{contract.LabelChange: "restart", contract.LabelChangeGitops: "1", labelConfigRefsChanged: "1",
		contract.LabelRepoCommitPaths: "containers[web].env[X]"}
	f := FactsOf(l)
	// database internals: no workload commit reaches them; the model's out_of_band is drift-blind there
	if r := ResolveFull("db_latency", "db_internal", "out_of_band", f); r.Origin != decide.UnknownO || !r.ConfigRefs {
		t.Fatalf("off: %+v", r)
	}
	if r := ResolveFull("db_latency", "db_internal", "out_of_band", f.WithFixes(fxOrigin)); r.Origin != decide.OutOfBand || r.ConfigRefs || r.Source != SourceModel {
		t.Fatalf("on: %+v", r)
	}
	// a commit whose fields are outside the place's surface: not the repository finding for it
	if r := ResolveFull("probe_misconfiguration", "probe", "no_change", f.WithFixes(fxOrigin)); r.Origin != decide.NoChange || r.ConfigRefs {
		t.Fatalf("probe, env commit, on: %+v", r)
	}
	// negative: a commit that does explain the place is still not trusted when a referenced ConfigMap changed after it
	if r := ResolveFull("crash_loop_bad_config", "startup_config", "gitops_change", f.WithFixes(fxOrigin)); r.Origin != decide.UnknownO || !r.ConfigRefs {
		t.Fatalf("startup_config, on: %+v", r)
	}
	// without the commit's fields anything that a commit can reach fits: unchanged
	delete(l, contract.LabelRepoCommitPaths)
	if r := ResolveFull("crash_loop_bad_config", "startup_config", "out_of_band", FactsOf(l).WithFixes(fxOrigin)); r.Origin != decide.UnknownO || !r.ConfigRefs {
		t.Fatalf("no paths, on: %+v", r)
	}
}

// A drift restored after the symptom started (kube_state drift memory) backs an out_of_band origin; it never makes a
// resync, and without the label the origin is cut as before.
func TestFixesDriftRestored(t *testing.T) {
	l := map[string]string{labelDrift: "0", labelDriftObjects: "none", contract.LabelChange: "image"}
	if r := ResolveFull("config_drift", "image", "out_of_band", FactsOf(l)); r.Origin != decide.UnknownO {
		t.Fatalf("no drift: %+v", r)
	}
	l[labelDriftRestored] = "1"
	if r := ResolveFull("config_drift", "image", "out_of_band", FactsOf(l)); r.Origin != decide.OutOfBand || r.Unverified {
		t.Fatalf("restored: %+v", r)
	}
	if fix := PlatformFix("", &contract.Conclusion{Category: "config_drift"}, contract.Symptom{Target: contract.Target{Labels: l}}); fix != nil {
		t.Fatalf("restored drift resynced: %+v", fix)
	}
	l[labelDriftRestored] = "0"
	if r := ResolveFull("config_drift", "image", "out_of_band", FactsOf(l)); r.Origin != decide.UnknownO {
		t.Fatalf("restored 0: %+v", r)
	}
}

// A stray object that names the drifted object: no resync. One that names another object changes nothing.
func TestFixesStrayDrivesNoResync(t *testing.T) {
	l := map[string]string{labelDrift: "1", labelDriftKind: "Deployment", labelDriftName: "api", labelDriftObjects: "Deployment/api"}
	c := &contract.Conclusion{Category: "config_drift"}
	s := contract.Symptom{Target: contract.Target{Labels: l}}
	if PlatformFix("", c, s) == nil {
		t.Fatal("no label: resync")
	}
	l[labelStrayDrives] = "CronJob/other>Deployment/worker"
	if PlatformFix("", c, s) == nil {
		t.Fatal("a stray about another object: resync as before")
	}
	l[labelStrayDrives] = "CronJob/other>Deployment/worker+CronJob/scaler>Deployment/api"
	if f := PlatformFix("", c, s); f != nil {
		t.Fatalf("stray drives the drift: %+v", f)
	}
	if got := StrayDrives(l, "Deployment", "api"); !reflect.DeepEqual(got, []string{"CronJob/scaler"}) {
		t.Fatal(got)
	}
}
