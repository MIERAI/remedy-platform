package main

import (
	"os"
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
		base := map[string]string{g.File: read(g.File), "storefront/app.yaml": read("storefront/app.yaml")}
		final := map[string]string{g.File: base[g.File], "storefront/app.yaml": base["storefront/app.yaml"]}
		for _, r := range g.Replace {
			final[g.File] = strings.Replace(final[g.File], r.Old, r.New, 1)
		}
		h := gitopsHistory(final, s, "abc1234")
		if len(h) != 2 || h[0].tree[g.File] != base[g.File] || h[1].tree[g.File] != final[g.File] || h[1].msg != g.Message ||
			h[0].tree["storefront/app.yaml"] != base["storefront/app.yaml"] {
			t.Errorf("%s: history %+v", s.ID, h)
		}
		if h := gitopsHistory(base, s, "abc1234"); h != nil {
			t.Errorf("%s: history of a tree without the change: %+v", s.ID, h)
		}
	}
	if h := gitopsHistory(map[string]string{"a": "b"}, &Scenario{}, "x"); h != nil || gitopsHistory(map[string]string{"a": "b"}, nil, "x") != nil {
		t.Error("history without git steps")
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
	sym.Target.Labels = nil
	if d := commitDates(sym, 2); !d[1].Equal(start.Add(-5 * time.Minute)) {
		t.Fatalf("no lead: %v", d)
	}
	if d := commitDates(contract.Symptom{}, 1); !d[0].IsZero() {
		t.Fatalf("no start: %v", d)
	}
}
