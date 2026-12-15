package axisrules

import (
	"reflect"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

var fxOnlyCause = Fixes{RevertOnlyCause: true}

// causeFacts: a commit changing paths of the target, a rollout after it; configRefs = the referenced-configuration
// label ("" = the check did not run).
func causeFacts(paths, configRefs string) Facts {
	l := map[string]string{contract.LabelChange: "restart", contract.LabelChangeGitops: "1", contract.LabelRepoCommitPaths: paths}
	if configRefs != "" {
		l[labelConfigRefsChanged] = configRefs
	}
	return FactsOfTarget("worker", l)
}

// decideFor: the action for the resolved conclusion (the model said gitops_change), and for an origin given as
// gitops_change directly (a rule's conclusion, or a template fix in pr mode).
func decideFor(t *testing.T, f Facts, w decide.Where) (resolved, forced, template decide.Decision) {
	t.Helper()
	r := ResolveFull("runtime_config_value", string(w), "gitops_change", f)
	resolved = Decide(Input{Category: "runtime_config_value", Axes: r.Axes, Facts: f})
	ax := decide.Axes{Where: w, Origin: decide.GitopsChange}
	forced = Decide(Input{Category: "runtime_config_value", Axes: ax, Facts: f})
	tpl := &contract.FixSpec{Plugin: "gitops", Op: "set-env", Fields: map[string]any{}}
	template = Decide(Input{Category: "runtime_config_value", Axes: ax, Facts: f, Fix: tpl, Template: true, Mode: TemplatePR})
	return
}

// The zoo cases: an unrelated debug sidecar added in the same commit as the worker's env / envFrom. The commit is only
// part of the cause: report-only (no revert, no template fix), with and without the referenced-configuration fact.
// Off: reverted, as before.
func TestRevertOnlyCauseMotivating(t *testing.T) {
	for _, paths := range []string{"containers[debug],containers[worker].env[TX_TIMEOUT],shareProcessNamespace",
		"containers[debug],containers[worker].envFrom,shareProcessNamespace"} {
		for _, refs := range []string{"", "0", "1", "unknown"} {
			off := causeFacts(paths, refs)
			on := off.WithFixes(fxOnlyCause)
			for _, w := range []decide.Where{decide.RuntimeConfig, decide.StartupConfig} {
				res, forced, tpl := decideFor(t, on, w)
				if res.Kind == decide.Revert || res.Fix != nil {
					t.Errorf("%s %q %s resolved: %+v", paths, refs, w, res)
				}
				if !forced.BeyondCause || !tpl.BeyondCause {
					t.Errorf("%s %q %s: not marked as beyond the cause", paths, refs, w)
				}
				if forced.Kind != decide.ReportOnly || tpl.Kind != decide.ReportOnly || forced.Fix != nil || tpl.Fix != nil {
					t.Errorf("%s %q %s: forced %+v template %+v", paths, refs, w, forced, tpl)
				}
				// the origin is not this switch's
				if a, b := ResolveFull("runtime_config_value", string(w), "gitops_change", off), ResolveFull("runtime_config_value", string(w), "gitops_change", on); !reflect.DeepEqual(a, b) {
					t.Errorf("origin changed: %+v vs %+v", a, b)
				}
				if refs == "" || refs == "0" {
					if res, _, _ := decideFor(t, off, w); res.Kind != decide.Revert {
						t.Errorf("%s %q %s off: %+v", paths, refs, w, res)
					}
				}
			}
		}
	}
}

// A clean causal commit (the env value is in the repository and nothing else fault-related changed) is reverted; so is
// one whose other changes are kept by the partial revert. A value from outside the repository (config refs) is not.
func TestRevertOnlyCauseClean(t *testing.T) {
	for _, paths := range []string{"containers[worker].env[TX_TIMEOUT]", "containers[worker].env[TX_TIMEOUT],shareProcessNamespace,strategy,containers[worker].terminationMessagePath"} {
		for _, refs := range []string{"", "0"} {
			f := causeFacts(paths, refs).WithFixes(fxOnlyCause)
			if res, forced, _ := decideFor(t, f, decide.RuntimeConfig); res.Kind != decide.Revert || forced.Kind != decide.Revert {
				t.Errorf("%s %q: %+v %+v", paths, refs, res, forced)
			}
		}
		for _, refs := range []string{"1", "unknown"} {
			f := causeFacts(paths, refs).WithFixes(fxOnlyCause)
			res, forced, tpl := decideFor(t, f, decide.RuntimeConfig)
			if res.Kind == decide.Revert || forced.Kind != decide.ReportOnly || tpl.Kind != decide.ReportOnly {
				t.Errorf("%s %q only a condition: %+v %+v %+v", paths, refs, res, forced, tpl)
			}
		}
	}
	// fault-related extras outside the surface: a probe changed with the env
	f := causeFacts("containers[worker].env[TX_TIMEOUT],containers[worker].livenessProbe", "").WithFixes(fxOnlyCause)
	if _, forced, _ := decideFor(t, f, decide.RuntimeConfig); forced.Kind != decide.ReportOnly {
		t.Errorf("probe extra: %+v", forced)
	}
	// pod-level places keep today's meaning of a whole container (it fits): reverted
	f = causeFacts("containers[debug],replicas", "").WithFixes(fxOnlyCause)
	if d := Decide(Input{Category: "scheduling_failure", Axes: decide.Axes{Where: decide.Scheduling, Origin: decide.GitopsChange}, Facts: f}); d.Kind != decide.Revert {
		t.Errorf("pod level: %+v", d)
	}
}

// Off: every decision as before; on: a decision changes only to report-only, and only where revertBeyondCause holds.
func TestRevertOnlyCauseOffUnchanged(t *testing.T) {
	facts := []Facts{{}, causeFacts("containers[debug],containers[worker].env[TX_TIMEOUT],shareProcessNamespace", ""),
		causeFacts("containers[debug],containers[worker].envFrom,shareProcessNamespace", "1"), causeFacts("containers[worker].env[X]", ""),
		causeFacts("containers[worker].env[X]", "1"), causeFacts("containers[debug],replicas", ""), causeFacts("", ""),
		{Rollout: true, Repo: RepoYes, CommitPaths: []string{"schedulingGates", "strategy"}}}
	for c := range Legacy {
		for _, w := range append(decide.Wheres, "") {
			for _, o := range append(decide.Origins, "") {
				for _, f := range facts {
					a := ResolveFull(c, string(w), string(o), f)
					on := f.WithFixes(fxOnlyCause)
					if b := ResolveFull(c, string(w), string(o), on); !reflect.DeepEqual(a, b) {
						t.Fatalf("origin %s %s %s: %+v vs %+v", c, w, o, a, b)
					}
					in := Input{Category: c, Axes: a.Axes, Facts: f}
					in0, in1 := in, in
					in0.Facts, in1.Facts = f.WithFixes(Fixes{}), on
					d, d0, d1 := Decide(in), Decide(in0), Decide(in1)
					if !reflect.DeepEqual(d, d0) {
						t.Fatalf("off %s %+v: %+v vs %+v", c, a.Axes, d, d0)
					}
					if !reflect.DeepEqual(d, d1) && (d1.Kind != decide.ReportOnly || !on.revertBeyondCause(a.Where)) {
						t.Fatalf("on %s %+v: %+v vs %+v", c, a.Axes, d, d1)
					}
				}
			}
		}
	}
}

// Not known is report-only with the switch: no commit paths, a cut list, a path that does not say what changed. Off:
// reverted as before (revertable's fallback without paths).
func TestRevertOnlyCauseUnknownPaths(t *testing.T) {
	noPaths := FactsOfTarget("worker", map[string]string{contract.LabelChange: "restart", contract.LabelChangeGitops: "1"})
	cut := causeFacts("containers[worker].env[TX_TIMEOUT],…", "")
	if cut.CommitPaths != nil {
		t.Fatalf("cut list read as paths: %v", cut.CommitPaths)
	}
	whole := causeFacts("(object)", "")
	ellipsis := Facts{Rollout: true, Repo: RepoYes, CommitPaths: []string{"containers[worker].env[TX_TIMEOUT]", "…"}}
	for name, f := range map[string]Facts{"no paths": noPaths, "cut": cut, "(object)": whole, "…": ellipsis} {
		for _, w := range []decide.Where{decide.RuntimeConfig, decide.StartupConfig, decide.Scheduling} {
			ax := decide.Axes{Where: w, Origin: decide.GitopsChange}
			if d := Decide(Input{Category: "runtime_config_value", Axes: ax, Facts: f}); d.Kind != decide.Revert {
				t.Errorf("%s %s off: %+v", name, w, d)
			}
			on := f.WithFixes(fxOnlyCause)
			if d := Decide(Input{Category: "runtime_config_value", Axes: ax, Facts: on}); d.Kind != decide.ReportOnly || d.Fix != nil {
				t.Errorf("%s %s on: %+v", name, w, d)
			}
		}
	}
	// upstream-only stays as it is (never reverted, not report-only by this switch)
	up := FactsOf(map[string]string{"remedy_change_upstream": "api"}).WithFixes(fxOnlyCause)
	if d := Decide(Input{Category: "runtime_config_value", Axes: decide.Axes{Where: decide.RuntimeConfig, Origin: decide.GitopsChange}, Facts: up}); d.Kind != decide.Keep {
		t.Errorf("upstream only: %+v", d)
	}
}

// Case (b) changes only the action: the origin stays gitops_change from the repository whatever the label (the
// origin → unknown step of the removed recent_change.config_refs is not back), and off the label changes nothing.
func TestRevertOnlyCauseConditionKeepsOrigin(t *testing.T) {
	for _, refs := range []string{"", "0", "1", "unknown"} {
		f := causeFacts("containers[worker].env[TX_TIMEOUT]", refs)
		for _, ff := range []Facts{f, f.WithFixes(fxOnlyCause)} {
			if r := ResolveFull("runtime_config_value", "runtime_config", "out_of_band", ff); r.Origin != decide.GitopsChange || r.Source != SourceRepo {
				t.Errorf("%q: %+v", refs, r)
			}
		}
		if res, _, _ := decideFor(t, f, decide.RuntimeConfig); res.Kind != decide.Revert {
			t.Errorf("%q off: %+v", refs, res)
		}
		res, forced, _ := decideFor(t, f.WithFixes(fxOnlyCause), decide.RuntimeConfig)
		if fires := refs == "1" || refs == "unknown"; fires != (res.Kind == decide.ReportOnly) || fires != (forced.Kind == decide.ReportOnly) {
			t.Errorf("%q on: %+v %+v", refs, res, forced)
		}
	}
}

// Case (b) applies only where the read configuration can be the cause. The zoo case g2-worker-scheduling-gate-left: the
// commit added a scheduling gate (the whole cause), the worker references a Secret the check could not confirm ("?"):
// at the scheduling place the reference is not the cause, so the commit is reverted. The same labels at a
// configuration place stay report-only.
func TestRevertOnlyCauseConditionOnlyAtConfigPlaces(t *testing.T) {
	l := map[string]string{contract.LabelChange: "rollout", contract.LabelChangeGitops: "1", contract.LabelRepoCommitPaths: "schedulingGates,strategy",
		labelConfigRefsChanged: "?", "remedy_repo_config_refs": "Secret/postgres-app:repo"}
	f := FactsOfTarget("worker", l).WithFixes(Fixes{Origin: true, RevertOnlyCause: true})
	if f.OnlyCondition(decide.Scheduling) {
		t.Fatal("only a condition at scheduling")
	}
	r := ResolveFull("scheduling_failure", "scheduling", "gitops_change", f)
	if r.Origin != decide.GitopsChange {
		t.Fatalf("origin: %+v", r)
	}
	if d := Decide(Input{Category: "scheduling_failure", Axes: r.Axes, Facts: f}); d.Kind != decide.Revert {
		t.Fatalf("scheduling with config_refs ?: %+v", d)
	}
	for _, w := range []decide.Where{decide.Image, decide.Probe, decide.Resources} {
		if f.OnlyCondition(w) {
			t.Errorf("only a condition at %s", w)
		}
	}
	env := FactsOfTarget("worker", map[string]string{contract.LabelChange: "restart", contract.LabelChangeGitops: "1",
		contract.LabelRepoCommitPaths: "containers[worker].env[X]", labelConfigRefsChanged: "?"}).WithFixes(fxOnlyCause)
	for _, w := range []decide.Where{decide.StartupConfig, decide.RuntimeConfig, decide.Credentials} {
		if !env.OnlyCondition(w) {
			t.Errorf("not only a condition at %s", w)
		}
	}
	if d := Decide(Input{Category: "runtime_config_value", Axes: decide.Axes{Where: decide.RuntimeConfig, Origin: decide.GitopsChange}, Facts: env}); d.Kind != decide.ReportOnly {
		t.Errorf("runtime_config with config_refs ?: %+v", d)
	}
}
