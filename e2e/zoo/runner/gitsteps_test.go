package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGitStepsMatch: every git step's `old` text occurs exactly once in the gitops template (scenarios and drafts),
// so an injection cannot silently miss after the manifests change.
func TestGitStepsMatch(t *testing.T) {
	for _, dir := range []string{"../scenarios", "../scenarios/heldout", "../scenarios/drafts"} {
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
