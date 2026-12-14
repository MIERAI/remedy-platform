package axisrules_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

// The default tier is the action policy as it was before tiers (design §6.22): Decide, Expected and PlatformFix over
// every combination of category × where × origin × fix (none / model template / platform fix) × template mode ×
// repository-commit facts, and of category × layer × drift facts, give the output recorded in
// testdata/default-tier.snapshot.gz. The snapshot was generated from main before the tiers existed (the three adapters
// below were then the plain calls) and is fixed here: any difference is a change of the default tier.

var updateSnapshot = flag.Bool("update-default-tier-snapshot", false, "rewrite testdata/default-tier.snapshot.gz")

func snapDecide(in axisrules.Input) decide.Decision {
	in.Tier = decide.TierDefault
	return axisrules.Decide(in)
}
func snapExpected(a decide.Axes, pr bool) string {
	return axisrules.Expected(decide.TierDefault, a, pr)
}
func snapPlatformFix(c *contract.Conclusion, s contract.Symptom) *contract.FixSpec {
	return axisrules.PlatformFix(decide.TierDefault, c, s)
}

const snapshotFile = "testdata/default-tier.snapshot.gz"

// snapshotCategories: every category with a policy entry, a category without one, the new names' empty category.
func snapshotCategories() []string {
	var cs []string
	for c := range decide.Policies {
		cs = append(cs, c)
	}
	sort.Strings(cs)
	return append(cs, "crash_loop_bad_config", "dependency_failure", "")
}

// snapshotFacts: repository-commit facts (none, repository yes / no, image change, single-workload commits of each
// field surface, a commit that changed other objects, a commit whose fields are not known).
func snapshotFacts() []struct {
	name string
	f    axisrules.Facts
} {
	yes := func(paths ...string) axisrules.Facts {
		return axisrules.Facts{Rollout: true, Repo: axisrules.RepoYes, CommitPaths: paths}
	}
	return []struct {
		name string
		f    axisrules.Facts
	}{
		{"none", axisrules.Facts{}},
		{"repo-yes", axisrules.Facts{Rollout: true, Repo: axisrules.RepoYes}},
		{"repo-yes-image", axisrules.Facts{Rollout: true, Repo: axisrules.RepoYes, ImageChanged: true}},
		{"repo-no", axisrules.Facts{Repo: axisrules.RepoNo}},
		{"drift", axisrules.Facts{Drift: true, DriftOnTarget: true}},
		{"env", yes("containers[app].env")},
		{"image", yes("containers[app].image")},
		{"resources", yes("containers[app].resources.limits.cpu")},
		{"probe", yes("containers[app].livenessProbe.httpGet.path")},
		{"replicas", yes("replicas")},
		{"nodeSelector", yes("nodeSelector")},
		{"ports", yes("containers[app].ports")},
		{"template.metadata", yes("template.metadata")},
		{"object", yes("(object)")},
		{"env+others", axisrules.Facts{Rollout: true, Repo: axisrules.RepoYes, CommitPaths: []string{"containers[app].env"}, CommitOthers: []string{"Secret/x"}}},
	}
}

func fixString(f *contract.FixSpec) string {
	if f == nil {
		return "-"
	}
	b, _ := json.Marshal(f)
	return string(b)
}

// defaultTierSnapshot: one line per combination.
func defaultTierSnapshot() []string {
	var out []string
	wheres := append([]decide.Where{""}, decide.Wheres...)
	origins := append([]decide.Origin{""}, decide.Origins...)
	fixes := []struct {
		name string
		fix  *contract.FixSpec
		tpl  bool
	}{
		{"none", nil, false},
		{"template", &contract.FixSpec{Plugin: "gitops", Op: "set-resources", Path: "containers[app].resources.limits.memory", Value: "512Mi"}, true},
		{"platform", &contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"kind": "Deployment", "name": "web"}}, false},
	}
	modes := []axisrules.TemplateMode{"", axisrules.TemplatePR, axisrules.TemplateSuggest}
	for _, c := range snapshotCategories() {
		for _, w := range wheres {
			for _, o := range origins {
				for _, fx := range fixes {
					for _, m := range modes {
						for _, f := range snapshotFacts() {
							d := snapDecide(axisrules.Input{Category: c, Axes: decide.Axes{Where: w, Origin: o}, Fix: fx.fix, Template: fx.tpl, Mode: m, Facts: f.f})
							out = append(out, fmt.Sprintf("decide\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%v", c, w, o, fx.name, m, f.name, d.Kind, fixString(d.Fix), d.Suggest))
						}
					}
				}
			}
		}
	}
	for _, w := range wheres {
		for _, o := range origins {
			for _, pr := range []bool{true, false} {
				out = append(out, fmt.Sprintf("expected\t%s\t%s\t%v\t%s", w, o, pr, snapExpected(decide.Axes{Where: w, Origin: o}, pr)))
			}
		}
	}
	// drift facts as kube_state writes them in the default tier (no remedy_k8s_drift_env: only the lab tier writes it)
	labels := []struct {
		name string
		l    map[string]string
	}{
		{"none", nil},
		{"drift0", map[string]string{"remedy_k8s_drift": "0", "remedy_k8s_drift_kind": "", "remedy_k8s_drift_name": ""}},
		{"drift1", map[string]string{"remedy_k8s_drift": "1", "remedy_k8s_drift_kind": "Deployment", "remedy_k8s_drift_name": "web"}},
		{"drift1-svc", map[string]string{"remedy_k8s_drift": "1", "remedy_k8s_drift_kind": "Service", "remedy_k8s_drift_name": "api"}},
		{"drift1-env-evidence", map[string]string{"remedy_k8s_drift": "1", "remedy_k8s_drift_kind": "Deployment", "remedy_k8s_drift_name": "worker", "remedy_k8s_env_changed": "1"}},
		{"drift0-env-evidence", map[string]string{"remedy_k8s_drift": "0", "remedy_k8s_drift_kind": "", "remedy_k8s_drift_name": "", "remedy_k8s_env_changed": "1"}},
		{"drift2", map[string]string{"remedy_k8s_drift": "2", "remedy_k8s_drift_kind": "", "remedy_k8s_drift_name": ""}},
		{"drift1-nokind", map[string]string{"remedy_k8s_drift": "1", "remedy_k8s_drift_name": "web"}},
		{"drift1-noname", map[string]string{"remedy_k8s_drift": "1", "remedy_k8s_drift_kind": "Deployment"}},
		{"drift1-undeclared", map[string]string{"remedy_k8s_drift": "1", "remedy_k8s_drift_kind": "Deployment", "remedy_k8s_drift_name": "web", "remedy_k8s_drift_undeclared": "nodeSelector"}},
	}
	for _, c := range snapshotCategories() {
		for _, layer := range []contract.Layer{contract.L0NoFix, contract.L1Config, contract.L2Spec, contract.L3Code} {
			for _, l := range labels {
				s := contract.Symptom{Target: contract.Target{Name: "web", Labels: l.l}}
				out = append(out, fmt.Sprintf("platformfix\t%s\t%s\t%s\t%s", c, layer, l.name, fixString(snapPlatformFix(&contract.Conclusion{Category: c, Layer: layer}, s))))
			}
		}
	}
	for _, l := range labels {
		out = append(out, fmt.Sprintf("platformfix\tnil\t-\t%s\t%s", l.name, fixString(snapPlatformFix(nil, contract.Symptom{Target: contract.Target{Labels: l.l}}))))
	}
	return out
}

func TestDefaultTierSnapshot(t *testing.T) {
	got := defaultTierSnapshot()
	if *updateSnapshot {
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		_, _ = io.WriteString(zw, strings.Join(got, "\n")+"\n")
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(snapshotFile, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %d lines", len(got))
		return
	}
	fh, err := os.Open(snapshotFile)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	zr, err := gzip.NewReader(fh)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	sc := bufio.NewScanner(zr)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		want = append(want, sc.Text())
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("%d combinations, snapshot has %d", len(got), len(want))
	}
	diffs := 0
	for i := range got {
		if got[i] != want[i] {
			if diffs < 20 {
				t.Errorf("line %d:\n got  %s\n want %s", i+1, got[i], want[i])
			}
			diffs++
		}
	}
	t.Logf("default tier: %d combinations compared with the snapshot from main, %d differ", len(got), diffs)
	if diffs > 0 {
		t.Errorf("%d of %d combinations differ from the default-tier snapshot", diffs, len(got))
	}
}
