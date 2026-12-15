package axisrules

import (
	"reflect"
	"slices"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

var fxNet = Fixes{RevertNetworkFields: true}

// netFacts: a repository commit (the platform's finding) changing paths of the target web, a rollout after it;
// others: the other objects it changed ("" = none).
func netFacts(paths, others string) Facts {
	l := map[string]string{contract.LabelChange: "rollout", contract.LabelChangeGitops: "1", contract.LabelRepoCommitPaths: paths}
	if others != "" {
		l[contract.LabelRepoCommitOthers] = others
	}
	return FactsOfTarget("web", l)
}

// netDecide: the model concluded network / gitops_change; the resolved axes and the decision on them.
func netDecide(f Facts) (Resolution, decide.Decision) {
	r := ResolveFull("network_issue", string(decide.Network), string(decide.GitopsChange), f)
	return r, Decide(Input{Category: "network_issue", Axes: r.Axes, Facts: f})
}

// hostAliases is in the network place's fix surface only with the switch.
func TestNetworkSurfaceSwitch(t *testing.T) {
	if slices.Contains(FixSurface(decide.Network), "hostAliases") || slices.Contains(FixSurfaceIn(Fixes{}, decide.Network), "hostAliases") ||
		slices.Contains(FixSurfaceIn(fxOrigin, decide.Network), "hostAliases") {
		t.Fatal("off: hostAliases in the network surface")
	}
	on := FixSurfaceIn(fxNet, decide.Network)
	if !slices.Contains(on, "hostAliases") || !reflect.DeepEqual(on[:len(on)-1], FixSurface(decide.Network)) {
		t.Fatalf("on: %v", on)
	}
	for _, w := range decide.Wheres {
		if w != decide.Network && !reflect.DeepEqual(FixSurfaceIn(fxNet, w), FixSurface(w)) {
			t.Errorf("on: surface of %s changed", w)
		}
	}
	if FaultRelated("hostAliases") {
		t.Error("FaultRelated is not this switch's (partial revert unchanged)")
	}
}

// The motivating case: a single-workload commit that changed only web's hostAliases. Off: the commit does not fit the
// network place (origin unknown), report-only. On: gitops_change from the repository, revert-change.
func TestNetworkRevertMotivating(t *testing.T) {
	off := netFacts("hostAliases", "")
	r, d := netDecide(off)
	if r.Origin != decide.UnknownO || d.Kind != decide.ReportOnly || d.Fix != nil {
		t.Fatalf("off: %+v %+v", r, d)
	}
	on := off.WithFixes(fxNet)
	r, d = netDecide(on)
	if r.Origin != decide.GitopsChange || r.Source != SourceRepo {
		t.Fatalf("on: origin %+v", r)
	}
	if d.Kind != decide.Revert || d.Fix == nil || d.Fix.Plugin != "gitops" || d.Fix.Op != decide.OpRevertChange || d.Suggest {
		t.Fatalf("on: %+v", d)
	}
	// every pod template network field, alone or together
	for _, p := range []string{"dnsPolicy", "dnsConfig", "dnsConfig.nameservers", "hostNetwork", "containers[web].ports[http]",
		"initContainers[init].ports[x]", "hostAliases,dnsConfig,containers[web].ports[http]"} {
		if _, d := netDecide(netFacts(p, "").WithFixes(fxNet)); d.Kind != decide.Revert {
			t.Errorf("%s: %+v", p, d)
		}
	}
}

// Each condition refuses on its own: report-only, no fix, as before the switch.
func TestNetworkRevertRefusals(t *testing.T) {
	ax := decide.Axes{Where: decide.Network, Origin: decide.GitopsChange}
	for _, c := range []struct {
		name string
		f    Facts
	}{
		{"model-only origin: no repository finding", FactsOfTarget("web", map[string]string{contract.LabelChange: "rollout", contract.LabelRepoCommitPaths: "hostAliases"})},
		{"repository says no", FactsOfTarget("web", map[string]string{contract.LabelChange: "rollout", contract.LabelChangeGitops: "0", contract.LabelRepoCommitPaths: "hostAliases"})},
		{"no rollout of the target", FactsOfTarget("web", map[string]string{contract.LabelChangeGitops: "1", contract.LabelRepoCommitPaths: "hostAliases"})},
		{"upstream workload's commit only", FactsOfTarget("web", map[string]string{labelUpstream: "api", labelUpstreamPaths: "hostAliases"})},
		{"pods changed in place", FactsOfTarget("web", map[string]string{contract.LabelChange: "rollout", contract.LabelChangeGitops: "1", contract.LabelRepoCommitPaths: "hostAliases", labelPodMutated: "1"})},
		{"drift on the target", FactsOfTarget("web", map[string]string{contract.LabelChange: "rollout", contract.LabelChangeGitops: "1", contract.LabelRepoCommitPaths: "hostAliases", labelDrift: "1", labelDriftObjects: "Deployment/web"})},
		{"multi-workload commit", netFacts("hostAliases", "Deployment/api")},
		{"commit also changed a Service", netFacts("containers[web].ports[http]", "Service/web")},
		{"commit also changed a NetworkPolicy", netFacts("hostAliases", "NetworkPolicy/allow-web")},
		{"commit also changed an Ingress", netFacts("hostAliases", "Ingress/web")},
		{"a path outside the network fields", netFacts("hostAliases,containers[web].env[X]", "")},
		{"a non-fault path outside the network fields", netFacts("hostAliases,strategy", "")},
		{"pod labels (Service / NetworkPolicy selectors)", netFacts("template.metadata.labels.app", "")},
		{"a whole container", netFacts("containers[web]", "")},
		{"a malformed container path", netFacts("containers[web", "")},
		{"object-level change", netFacts("(object)", "")},
		{"cut path list", netFacts("hostAliases,…", "")},
		{"no path list", FactsOfTarget("web", map[string]string{contract.LabelChange: "rollout", contract.LabelChangeGitops: "1"})},
	} {
		f := c.f.WithFixes(fxNet)
		if _, d := netDecide(f); d.Kind != decide.ReportOnly || d.Fix != nil {
			t.Errorf("%s (resolved): %+v", c.name, d)
		}
		if d := Decide(Input{Category: "network_issue", Axes: ax, Facts: f}); d.Kind != decide.ReportOnly || d.Fix != nil {
			t.Errorf("%s (gitops_change given): %+v", c.name, d)
		}
	}
	// other origins and places are never this exception's
	f := netFacts("hostAliases", "").WithFixes(fxNet)
	for _, o := range []decide.Origin{decide.OutOfBand, decide.NoChange, decide.UnknownO} {
		if d := Decide(Input{Category: "network_issue", Axes: decide.Axes{Where: decide.Network, Origin: o}, Facts: f}); d.Kind != decide.ReportOnly {
			t.Errorf("origin %s: %+v", o, d)
		}
	}
	for _, w := range []decide.Where{decide.Dependency, decide.Credentials, decide.StrayObject, decide.Admission, decide.NodeComponent} {
		if d := Decide(Input{Category: "network_issue", Axes: decide.Axes{Where: w, Origin: decide.GitopsChange}, Facts: f}); d.Kind != decide.ReportOnly {
			t.Errorf("where %s: %+v", w, d)
		}
	}
}

// Pods changed in place refuse the exception whatever else holds (facts built directly, not from labels), with the
// gitops_change origin given as a model or rule would.
func TestNetworkRevertRefusesPodMutated(t *testing.T) {
	ax := decide.Axes{Where: decide.Network, Origin: decide.GitopsChange}
	ok := Facts{Rollout: true, Repo: RepoYes, CommitPaths: []string{"hostAliases"}}.WithFixes(fxNet)
	if d := Decide(Input{Category: "network_issue", Axes: ax, Facts: ok}); d.Kind != decide.Revert {
		t.Fatalf("baseline: %+v", d)
	}
	bad := Facts{Rollout: true, Repo: RepoYes, CommitPaths: []string{"hostAliases"}, PodMutated: true}.WithFixes(fxNet)
	if bad.networkRevert(decide.GitopsChange) {
		t.Fatal("networkRevert with pods changed in place")
	}
	if d := Decide(Input{Category: "network_issue", Axes: ax, Facts: bad}); d.Kind != decide.ReportOnly || d.Fix != nil {
		t.Fatalf("pods changed in place: %+v", d)
	}
}

// A model-filled template fix never stands at the network place (pr mode: report-only, the revert or nothing); in
// suggest mode the revert is a suggestion as at the other places. revert_only_cause and the allow-list apply as
// everywhere.
func TestNetworkRevertTemplateAllowOnlyCause(t *testing.T) {
	f := netFacts("hostAliases", "").WithFixes(fxNet)
	ax := decide.Axes{Where: decide.Network, Origin: decide.GitopsChange}
	tpl := &contract.FixSpec{Plugin: "gitops", Op: "set-env", Fields: map[string]any{}}
	if d := Decide(Input{Category: "network_issue", Axes: ax, Facts: f, Fix: tpl, Template: true, Mode: TemplatePR}); d.Kind != decide.ReportOnly || d.Fix != nil {
		t.Errorf("template pr: %+v", d)
	}
	if d := Decide(Input{Category: "network_issue", Axes: ax, Facts: f, Fix: tpl, Template: true, Mode: TemplateSuggest}); d.Kind != decide.Revert || !d.Suggest {
		t.Errorf("template suggest: %+v", d)
	}
	deny := &decide.AllowPolicy{Rules: []decide.AllowRule{{Where: "network"}}}
	if d := Decide(Input{Category: "network_issue", Axes: ax, Facts: f, Allow: deny}); d.Kind != decide.ReportOnly {
		t.Errorf("allow-list: %+v", d)
	}
	onlyResync := &decide.AllowPolicy{Default: []string{"gitops/resync"}}
	if d := Decide(Input{Category: "network_issue", Axes: ax, Facts: f, Allow: onlyResync}); d.Kind != decide.ReportOnly {
		t.Errorf("allow-list by op: %+v", d)
	}
	both := Fixes{RevertNetworkFields: true, RevertOnlyCause: true}
	if d := Decide(Input{Category: "network_issue", Axes: ax, Facts: netFacts("hostAliases", "").WithFixes(both)}); d.Kind != decide.Revert {
		t.Errorf("revert_only_cause, only the cause: %+v", d)
	}
}

// Off is as before, and on changes nothing but the network place: over categories × places × origins × facts (with
// the commits of this switch), the facts under the server's always-on parts decide and resolve the same with and
// without the switch, except where = network.
func TestNetworkRevertOffUnchanged(t *testing.T) {
	base := Fixes{Origin: true, StrayOverDrift: true, DriftMemory: true}
	on := base
	on.RevertNetworkFields = true
	facts := []Facts{{}, netFacts("hostAliases", ""), netFacts("containers[web].ports[http]", "Service/web"),
		netFacts("dnsConfig,containers[web].env[X]", ""), causeFacts("containers[worker].env[X]", "")}
	for c := range Legacy {
		for _, w := range append(decide.Wheres, "") {
			for _, o := range append(decide.Origins, "") {
				for _, f := range facts {
					a, b := ResolveFull(c, string(w), string(o), f), ResolveFull(c, string(w), string(o), f.WithFixes(Fixes{}))
					if !reflect.DeepEqual(a, b) {
						t.Fatalf("off resolve %s %s %s", c, w, o)
					}
					if da, db := Decide(Input{Category: c, Axes: a.Axes, Facts: f}), Decide(Input{Category: c, Axes: a.Axes, Facts: f.WithFixes(Fixes{})}); !reflect.DeepEqual(da, db) {
						t.Fatalf("off decide %s %+v", c, a.Axes)
					}
					ra, rb := ResolveFull(c, string(w), string(o), f.WithFixes(base)), ResolveFull(c, string(w), string(o), f.WithFixes(on))
					if ra.Where == decide.Network {
						continue
					}
					if !reflect.DeepEqual(ra, rb) {
						t.Fatalf("on resolve %s %s %s: %+v vs %+v", c, w, o, ra, rb)
					}
					if da, db := Decide(Input{Category: c, Axes: ra.Axes, Facts: f.WithFixes(base)}), Decide(Input{Category: c, Axes: ra.Axes, Facts: f.WithFixes(on)}); !reflect.DeepEqual(da, db) {
						t.Fatalf("on decide %s %+v: %+v vs %+v", c, ra.Axes, da, db)
					}
				}
			}
		}
	}
}

// Expected follows Decide: ExpectedIn with the switch off is Expected; on, only network / gitops_change changes (pr).
func TestExpectedNetworkFields(t *testing.T) {
	for _, w := range decide.Wheres {
		for _, o := range decide.Origins {
			a := decide.Axes{Where: w, Origin: o}
			for _, pr := range []bool{false, true} {
				off, on := Expected(decide.TierDefault, a, pr), ExpectedIn(fxNet, decide.TierDefault, a, pr)
				if ExpectedIn(Fixes{}, decide.TierDefault, a, pr) != off {
					t.Fatalf("off %+v", a)
				}
				want := off
				if w == decide.Network && o == decide.GitopsChange {
					want = "pr"
				}
				if on != want {
					t.Errorf("on %+v: %s, want %s", a, on, want)
				}
			}
		}
	}
}
