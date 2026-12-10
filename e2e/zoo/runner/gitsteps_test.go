package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// TestGitStepsMatch: every git step's `old` text occurs exactly once in the gitops template (scenarios and drafts),
// so an injection cannot silently miss after the manifests change.
func TestGitStepsMatch(t *testing.T) {
	for _, dir := range []string{"../scenarios", "../scenarios/heldout", "../scenarios/drafts", "../scenarios/revert", "../scenarios/evidence"} {
		ss, err := loadScenarios(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range ss {
			for _, st := range append(append([]Step{}, s.Inject.Steps...), s.Cleanup...) {
				if st.Git == nil {
					continue
				}
				b, err := os.ReadFile(filepath.Join("..", "gitops", filepath.FromSlash(st.Git.File)))
				if err != nil {
					t.Errorf("%s: %v", s.ID, err)
					continue
				}
				text := string(b)
				for _, r := range st.Git.Replace {
					if n := strings.Count(text, r.Old); n != 1 {
						t.Errorf("%s: %q occurs %d times in %s", s.ID, r.Old, n, st.Git.File)
					}
					text = strings.Replace(text, r.Old, r.New, 1)
				}
			}
		}
	}
}

// TestGitopsHistory: a fixture's tree replays as baseline + one commit per git step, so revert-change has the change
// to undo; a tree the steps do not undo to, or a scenario without git steps, stays one commit.
func TestGitopsHistory(t *testing.T) {
	ss, err := loadScenarios("../scenarios/revert")
	if err != nil {
		t.Fatal(err)
	}
	read := func(f string) string {
		b, err := os.ReadFile(filepath.Join("..", "gitops", filepath.FromSlash(f)))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, s := range ss {
		g := s.Inject.Steps[0].Git
		// each lane: the step changes that lane's copy of the file (zoob: base-zoob/..., its namespace); the other
		// lane's copy stays as it is
		for _, l := range lanes {
			f, other := l.file(g.File), lanes[0].file(g.File)
			if f == other {
				other = lanes[1].file(g.File)
			}
			text := strings.ReplaceAll(read(g.File), "storefront-zoo", l.ns())
			sub := strings.NewReplacer("@TAG@", "abc1234", "@NS@", l.ns())
			base := map[string]string{f: text, other: read(g.File), "storefront/app.yaml": read("storefront/app.yaml")}
			final := map[string]string{f: text, other: base[other], "storefront/app.yaml": base["storefront/app.yaml"]}
			for _, r := range g.Replace {
				final[f] = strings.Replace(final[f], sub.Replace(r.Old), sub.Replace(r.New), 1)
			}
			h := gitopsHistory(final, s, "abc1234", l)
			if len(h) != 2 || h[0].tree[f] != base[f] || h[1].tree[f] != final[f] || h[1].msg != sub.Replace(g.Message) ||
				h[0].tree["storefront/app.yaml"] != base["storefront/app.yaml"] || h[1].tree[other] != base[other] {
				t.Errorf("%s lane %s: history %+v", s.ID, l.env, h)
			}
			if h := gitopsHistory(base, s, "abc1234", l); h != nil {
				t.Errorf("%s lane %s: history of a tree without the change: %+v", s.ID, l.env, h)
			}
		}
	}
	if h := gitopsHistory(map[string]string{"a": "b"}, &Scenario{}, "x", lanes[0]); h != nil || gitopsHistory(map[string]string{"a": "b"}, nil, "x", lanes[0]) != nil {
		t.Error("history without git steps")
	}
}

// TestGitopsTreeLane: a fixture of lane zoob holds the scenario's change in zoob's files (what overlay zoob renders),
// with the zoob namespace, and lane zoo's files as at baseline (2026-12-09: the change was written under the zoo
// path, so the zoob fixture rendered a healthy config).
func TestGitopsTreeLane(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@localhost", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	const zooF = "storefront/base/api.yaml"
	files := map[string]string{} // one copy of the file per lane (every lane the runner knows: zoo, zoob, zooc)
	for _, l := range lanes {
		files[l.base+"/api.yaml"] = "image: api:v1\nns: " + l.ns() + "\n"
	}
	if err := writeTree(dir, files); err != nil {
		t.Fatal(err)
	}
	git("init", "-q", "-b", "main")
	git("add", "-A")
	git("commit", "-qm", "baseline")
	git("tag", "baseline")
	s := &Scenario{}
	s.Inject.Steps = []Step{{Git: &GitStep{File: zooF, Replace: []struct {
		Old string `yaml:"old"`
		New string `yaml:"new"`
	}{{Old: "image: api:v1\nns: @NS@", New: "image: api:@TAG@-bad\nns: @NS@"}}}}}
	for _, l := range lanes {
		tree, err := gitopsTree(context.Background(), dir, s, "t1", l)
		if err != nil {
			t.Fatalf("lane %s: %v", l.env, err)
		}
		f := l.file(zooF)
		if want := "image: api:t1-bad\nns: " + l.ns() + "\n"; tree[f] != want {
			t.Errorf("lane %s: %s = %q, want %q", l.env, f, tree[f], want)
		}
		for p, c := range files {
			if p != f && tree[p] != c {
				t.Errorf("lane %s: %s changed: %q", l.env, p, tree[p])
			}
		}
		if len(tree) != len(files) {
			t.Errorf("lane %s: tree has %d files, want %d", l.env, len(tree), len(files))
		}
	}
}

// TestFixtureLane: the lane of a fixture is its first incident's namespace (lane zoo when unknown).
func TestFixtureLane(t *testing.T) {
	f := Fixture{Incidents: []FixtureIncident{{Symptom: contract.Symptom{Target: contract.Target{Namespace: "storefront-zoob"}}}}}
	if l := fixtureLane(f); l.env != "zoob" {
		t.Errorf("zoob fixture: lane %s", l.env)
	}
	if l := fixtureLane(Fixture{}); l.env != "zoo" {
		t.Errorf("no incidents: lane %s", l.env)
	}
	if l := laneOf("other"); l.env != "zoo" {
		t.Errorf("unknown namespace: lane %s", l.env)
	}
}

// commitDates: the baseline a day before the symptom, scenario commits just before the recorded rollout.
func TestCommitDates(t *testing.T) {
	start := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	sym := contract.Symptom{StartsAt: start, Target: contract.Target{Labels: map[string]string{contract.LabelChangeLead: "120"}}}
	d := commitDates(sym, 3)
	if !d[0].Equal(start.Add(-24*time.Hour)) || !d[2].Equal(start.Add(-150*time.Second)) || !d[1].Before(d[2]) {
		t.Fatalf("%v", d)
	}
	// the live run's repository fact wins: the commit is dated where the live platform saw it (2026-12-09: affinity
	// change, repo commit 12 s and pod change 68 s before the symptom; dated from the pod change the rollout no longer
	// followed the commit within the sync window, and the live revert-change did not replay)
	sym.Target.Labels = map[string]string{contract.LabelChangeLead: "68", contract.LabelRepoCommitLead: "12"}
	if d := commitDates(sym, 2); !d[1].Equal(start.Add(-12 * time.Second)) {
		t.Fatalf("repo commit lead: %v", d)
	}
	sym.Target.Labels = map[string]string{contract.LabelRepoCommitLead: "x", contract.LabelChangeLead: "120"}
	if d := commitDates(sym, 2); !d[1].Equal(start.Add(-150 * time.Second)) {
		t.Fatalf("bad repo lead falls back to the change lead: %v", d)
	}
	sym.Target.Labels = nil
	if d := commitDates(sym, 2); !d[1].Equal(start.Add(-5 * time.Minute)) {
		t.Fatalf("no lead: %v", d)
	}
	if d := commitDates(contract.Symptom{}, 1); !d[0].IsZero() {
		t.Fatalf("no start: %v", d)
	}
}
