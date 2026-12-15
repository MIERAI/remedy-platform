package axisrules

import (
	"reflect"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

func TestFactsOfUpstreamCulprit(t *testing.T) {
	tgt := func(l map[string]string) contract.Target {
		return contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web", Labels: l}
	}
	dl := map[string]string{labelDeplocSuspect: "StatefulSet/postgres", labelDeplocChange: "1", labelDeplocPaths: "nodeSelector"}
	up := map[string]string{labelUpstream: "api+postgres", labelUpstreamPaths: ""}
	for _, c := range []struct {
		name    string
		l       map[string]string
		culprit string
		ok      bool
		paths   []string
	}{
		{"localization's suspect", dl, "StatefulSet/shop/postgres", true, []string{"nodeSelector"}},
		{"suspect of another kind", dl, "Deployment/shop/postgres", false, nil},
		{"suspect without a change", map[string]string{labelDeplocSuspect: "StatefulSet/postgres", labelDeplocChange: "0"}, "StatefulSet/shop/postgres", false, nil},
		{"upstream list", up, "Deployment/shop/postgres", true, nil},
		{"upstream list, cut paths", map[string]string{labelUpstream: "postgres", labelUpstreamPaths: "a,…"}, "Deployment/shop/postgres", true, nil},
		{"not in the list", up, "Deployment/shop/redis", false, nil},
		{"none", map[string]string{labelUpstream: "none"}, "Deployment/shop/none", false, nil},
		{"cross-namespace", dl, "StatefulSet/other/postgres", false, nil},
		{"the target itself", map[string]string{labelUpstream: "web"}, "Deployment/shop/web", false, nil},
		{"not a workload", dl, "Service/shop/postgres", false, nil},
		{"malformed", dl, "postgres", false, nil},
	} {
		f, kind, name, ok := FactsOfUpstream(tgt(c.l), c.culprit)
		if ok != c.ok {
			t.Errorf("%s: ok %v", c.name, ok)
			continue
		}
		if ok && (!f.Rollout || f.Repo != RepoYes || !reflect.DeepEqual(f.CommitPaths, c.paths) || name == "" || kind == "") {
			t.Errorf("%s: %+v %s %s", c.name, f, kind, name)
		}
	}
}

func TestDecideUpstream(t *testing.T) {
	f := Facts{Rollout: true, Repo: RepoYes, CommitPaths: []string{"nodeSelector"}}
	in := Input{Category: "scheduling_failure", Axes: decide.Axes{Where: decide.Scheduling, Origin: decide.GitopsChange}, Facts: f}
	dec, ok := DecideUpstream(in, "StatefulSet", "postgres")
	if !ok || !reflect.DeepEqual(dec.Fix, UpstreamRevertFix("StatefulSet", "postgres")) {
		t.Fatalf("%+v %v", dec, ok)
	}
	in.Axes.Where = decide.Dependency // a human's
	if _, ok := DecideUpstream(in, "StatefulSet", "postgres"); ok {
		t.Fatal("dependency place reverted")
	}
	in.Axes.Where = decide.Scheduling
	in.Allow = &decide.AllowPolicy{Default: []string{decide.ActionFix}} // the allow-list does not allow reverts
	if _, ok := DecideUpstream(in, "StatefulSet", "postgres"); ok {
		t.Fatal("revert past the allow-list")
	}
}
