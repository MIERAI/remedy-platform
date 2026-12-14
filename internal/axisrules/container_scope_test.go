package axisrules

import (
	"reflect"
	"slices"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

var fxScope = Fixes{ContainerScope: true}

// scopeFacts: a commit (followed by a rollout) whose only change is paths, with the target's failing containers
// failing ("" = no label: not known; "none" = known, none failing).
func scopeFacts(failing string, paths string) Facts {
	l := map[string]string{contract.LabelChange: "restart", contract.LabelChangeGitops: "1", contract.LabelRepoCommitPaths: paths}
	if failing != "" {
		l[labelFailingContainers] = failing
	}
	return FactsOfTarget("worker", l)
}

func TestWholeContainer(t *testing.T) {
	for p, want := range map[string]string{"containers[debug]": "debug", "initContainers[migrate]": "migrate"} {
		if n, ok := wholeContainer(p); !ok || n != want {
			t.Errorf("%s: %q %v", p, n, ok)
		}
	}
	for _, p := range []string{"containers[debug].image", "containers[debug].env[X]", "containers[debug", "volumes[x]", "replicas", "…", "(object)"} {
		if _, ok := wholeContainer(p); ok {
			t.Errorf("%s: whole container", p)
		}
	}
}

// The zoo cases: the worker's environment is wrong (stale env after a ConfigMap fix; a Secret in envFrom overriding a
// ConfigMap key) while a commit shortly before added an unrelated debug sidecar. On: the commit is not the origin and
// is not reverted, whether the worker is failing, nothing is, or it is not known. Off: as before (revert).
func TestContainerScopeUnrelatedSidecar(t *testing.T) {
	for _, w := range []decide.Where{decide.RuntimeConfig, decide.StartupConfig, decide.Credentials, decide.Probe, decide.Image, decide.Code} {
		for _, failing := range []string{"worker", "none", ""} {
			off := scopeFacts(failing, "containers[debug]")
			on := off.WithFixes(fxScope)
			if !off.commitFits(w) {
				t.Errorf("%s %q off: commit does not fit", w, failing)
			}
			if on.commitFits(w) || revertable(w, on) {
				t.Errorf("%s %q on: fits %v, revertable %v", w, failing, on.commitFits(w), revertable(w, on))
			}
			for _, o := range []string{"gitops_change", "out_of_band", "unknown", ""} {
				r := ResolveFull("runtime_config_value", string(w), o, on)
				if r.Origin == decide.GitopsChange || r.Source == SourceRepo {
					t.Errorf("%s %q %s on: %+v", w, failing, o, r)
				}
				if d := Decide(Input{Category: "runtime_config_value", Axes: r.Axes, Facts: on}); d.Kind == decide.Revert || d.Fix != nil {
					t.Errorf("%s %q %s on: decided %+v", w, failing, o, d)
				}
				// even an origin forced to gitops_change is not reverted
				if d := Decide(Input{Category: "runtime_config_value", Axes: decide.Axes{Where: w, Origin: decide.GitopsChange}, Facts: on}); d.Kind == decide.Revert {
					t.Errorf("%s %q forced gitops_change on: revert", w, failing)
				}
			}
		}
	}
	off := scopeFacts("worker", "containers[debug]")
	for _, w := range []decide.Where{decide.RuntimeConfig, decide.StartupConfig} {
		r := ResolveFull("runtime_config_value", string(w), "out_of_band", off)
		if r.Origin != decide.GitopsChange || Decide(Input{Category: "runtime_config_value", Axes: r.Axes, Facts: off}).Kind != decide.Revert {
			t.Errorf("%s off: %+v (the behaviour this switch changes)", w, r)
		}
	}
}

// The added container is the failing one: its image / its startup configuration is the fault, the commit that added
// it is the origin and its revert the fix.
func TestContainerScopeAddedContainerFails(t *testing.T) {
	for _, paths := range []string{"containers[debug]", "initContainers[debug]"} {
		f := scopeFacts("debug+worker", paths).WithFixes(fxScope)
		for _, w := range []decide.Where{decide.Image, decide.StartupConfig, decide.RuntimeConfig, decide.Probe} {
			if !f.commitFits(w) || !revertable(w, f) {
				t.Errorf("%s %s: fits %v revertable %v", paths, w, f.commitFits(w), revertable(w, f))
			}
			r := ResolveFull("image_pull_failure", string(w), "", f)
			if r.Origin != decide.GitopsChange {
				t.Errorf("%s %s: %+v", paths, w, r)
			}
			if d := Decide(Input{Category: "image_pull_failure", Axes: r.Axes, Facts: f}); d.Kind != decide.Revert {
				t.Errorf("%s %s: %+v", paths, w, d)
			}
		}
	}
}

// Pod-level places, and paths inside a container, are as before with the switch on; so is everything with it off.
func TestContainerScopePodLevelAndOff(t *testing.T) {
	facts := []Facts{
		scopeFacts("", "containers[debug]"), scopeFacts("none", "containers[debug]"), scopeFacts("worker", "containers[debug]"),
		scopeFacts("debug", "containers[debug]"), scopeFacts("", "containers[worker].env[X]"), scopeFacts("", "containers[debug].image"),
		scopeFacts("", "containers[debug],replicas"), scopeFacts("", "initContainers[x]"), scopeFacts("", ""),
	}
	pod := []decide.Where{decide.Scheduling, decide.Resources, decide.Capacity, decide.Network, decide.Observability}
	for _, f := range facts {
		for _, w := range decide.Wheres {
			changes := perContainerWheres[w] && slices.ContainsFunc(f.CommitPaths, isWhole)
			on := f.WithFixes(fxScope)
			if !changes && (on.commitFits(w) != f.commitFits(w) || revertable(w, on) != revertable(w, f) || on.upstreamFits(w) != f.upstreamFits(w)) {
				t.Errorf("%v %s: on %v/%v off %v/%v", f.CommitPaths, w, on.commitFits(w), revertable(w, on), f.commitFits(w), revertable(w, f))
			}
		}
		for _, w := range pod {
			if perContainerWheres[w] {
				t.Fatalf("%s is per container", w)
			}
		}
	}
	// off: the whole matrix as before (FailingContainers read or not)
	for c := range Legacy {
		for _, w := range append(decide.Wheres, "") {
			for _, o := range append(decide.Origins, "") {
				for _, f := range facts {
					g := f
					g.FailingContainers = nil
					a, b := ResolveFull(c, string(w), string(o), f), ResolveFull(c, string(w), string(o), g)
					if !reflect.DeepEqual(a, b) {
						t.Fatalf("%s %s %s %+v: %+v vs %+v", c, w, o, f, a, b)
					}
					if da, db := Decide(Input{Category: c, Axes: a.Axes, Facts: f}), Decide(Input{Category: c, Axes: a.Axes, Facts: g}); !reflect.DeepEqual(da, db) {
						t.Fatalf("decide %s %+v: %+v vs %+v", c, a.Axes, da, db)
					}
				}
			}
		}
	}
}

// An upstream workload's whole container is never one of the target's containers: with the switch it does not back a
// per-container place of the target.
func TestContainerScopeUpstream(t *testing.T) {
	f := FactsOf(map[string]string{labelUpstream: "api", labelUpstreamPaths: "containers[worker]", labelFailingContainers: "worker"})
	if !f.upstreamFits(decide.RuntimeConfig) || f.WithFixes(fxScope).upstreamFits(decide.RuntimeConfig) {
		t.Fatal("upstream whole container")
	}
	if !f.WithFixes(fxScope).upstreamFits(decide.Scheduling) {
		t.Fatal("upstream whole container, pod level")
	}
}

func TestContainerScopeLabel(t *testing.T) {
	if f := FactsOf(map[string]string{labelFailingContainers: "a+b"}); !reflect.DeepEqual(f.FailingContainers, []string{"a", "b"}) {
		t.Fatal(f.FailingContainers)
	}
	if f := FactsOf(map[string]string{labelFailingContainers: "none"}); f.FailingContainers != nil {
		t.Fatal(f.FailingContainers)
	}
}

func isWhole(p string) bool { _, ok := wholeContainer(p); return ok }
