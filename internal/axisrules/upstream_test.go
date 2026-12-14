package axisrules

import (
	"reflect"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/decide"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestFactsOfUpstream(t *testing.T) {
	base := map[string]string{contract.LabelChange: "none", contract.LabelChangeGitops: "0"}
	with := func(kv ...string) map[string]string {
		l := map[string]string{}
		for k, v := range base {
			l[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			l[kv[i]] = kv[i+1]
		}
		return l
	}
	for _, c := range []struct {
		l    map[string]string
		want Facts
	}{
		{base, Facts{Repo: RepoNo}}, // the switch off: no label, as before
		{with(labelUpstream, "none"), Facts{Repo: RepoNo}},
		{with(labelUpstream, "postgres", labelUpstreamPaths, ""), Facts{Repo: RepoNo, Upstream: true}},
		{with(labelUpstream, "postgres", labelUpstreamPaths, "nodeSelector,affinity"), Facts{Repo: RepoNo, Upstream: true, UpstreamPaths: []string{"nodeSelector", "affinity"}}},
		{with(labelUpstream, "postgres", labelUpstreamPaths, "nodeSelector,…"), Facts{Repo: RepoNo, Upstream: true}},
	} {
		if got := FactsOf(c.l); !reflect.DeepEqual(got, c.want) {
			t.Errorf("FactsOf(%v) = %+v, want %+v", c.l, got, c.want)
		}
	}
}

func TestResolveUpstream(t *testing.T) {
	noTarget := Facts{Repo: RepoNo}           // the target: no rollout, no commit
	up := Facts{Repo: RepoNo, Upstream: true} // … and an upstream commit with its rollout
	upPaths := func(p ...string) Facts { f := up; f.UpstreamPaths = p; return f }
	own := Facts{Rollout: true, Repo: RepoYes, Upstream: true} // the target's own commit and an upstream one
	for _, c := range []struct {
		name   string
		w      string
		f      Facts
		want   decide.Origin
		source string
		note   string
	}{
		{"without the upstream fact: cut (as before)", "scheduling", noTarget, decide.UnknownO, SourceFacts, "not supported"},
		{"upstream commit: kept", "scheduling", up, decide.GitopsChange, SourceModel, "depends on"},
		{"dependency place: kept", "dependency", up, decide.GitopsChange, SourceModel, "depends on"},
		{"paths that fit the place", "scheduling", upPaths("nodeSelector"), decide.GitopsChange, SourceModel, "depends on"},
		{"paths that do not fit", "scheduling", upPaths("containers[pg].env[X]"), decide.UnknownO, SourceFacts, "not supported"},
		{"inside the database: never a commit", "db_internal", up, decide.UnknownO, SourceFacts, "not supported"},
		{"system component: never a workload commit", "node_component", up, decide.UnknownO, SourceFacts, "not supported"},
		{"the target's own commit wins", "scheduling", own, decide.GitopsChange, SourceRepo, ""},
	} {
		r := ResolveFullIn(decide.VocabV03, "unknown", c.w, "gitops_change", c.f)
		if r.Origin != c.want || r.Source != c.source || (c.note == "") != (r.Note == "") || !strings.Contains(r.Note, c.note) {
			t.Errorf("%s: %+v", c.name, r)
		}
	}
}

func TestDecideNoRevertForUpstream(t *testing.T) {
	up := Facts{Repo: RepoNo, Upstream: true}
	a := decide.Axes{Where: decide.Scheduling, Origin: decide.GitopsChange}
	// without the target's own change the revert would undo the target's history: not proposed (the category's
	// action stands, as with an unknown origin)
	if d := Decide(Input{Category: "scheduling_failure", Axes: a, Facts: up}); d.Kind == decide.Revert {
		t.Fatalf("revert of the target for an upstream commit: %+v", d)
	}
	if d := Decide(Input{Category: "scheduling_failure", Axes: decide.Axes{Where: decide.Scheduling, Origin: decide.UnknownO}, Facts: up}); d.Kind == decide.Revert {
		t.Fatalf("unknown origin: %+v", d)
	}
	// the target's own rollout and commit: the revert as before
	own := Facts{Rollout: true, Repo: RepoYes, Upstream: true, CommitPaths: []string{"nodeSelector"}}
	if d := Decide(Input{Category: "scheduling_failure", Axes: a, Facts: own}); d.Kind != decide.Revert {
		t.Fatalf("own commit: %+v", d)
	}
	ownOff := own
	ownOff.Upstream = false
	if d := Decide(Input{Category: "scheduling_failure", Axes: a, Facts: ownOff}); d.Kind != decide.Revert {
		t.Fatalf("own commit, switch off: %+v", d)
	}
}
