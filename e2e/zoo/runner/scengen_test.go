package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MIERAI/remedy-platform/e2e/zoo/scengen"
)

// TestGeneratedScenariosLoad: every family × role scengen makes loads with the runner's own checks.
func TestGeneratedScenariosLoad(t *testing.T) {
	dir := t.TempDir()
	n := 0
	for _, f := range scengen.Families {
		for _, r := range scengen.Roles {
			m, err := scengen.Generate(scengen.Options{Family: f, Role: r, Seed: 5, N: 3})
			if err != nil {
				continue // a role the family does not have
			}
			for _, in := range m.Instances {
				if err := os.WriteFile(filepath.Join(dir, in.File), in.YAML, 0o644); err != nil {
					t.Fatal(err)
				}
				n++
			}
		}
	}
	ss, err := loadScenarios(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != n || n != 3*(5+5+3) {
		t.Fatalf("loaded %d of %d", len(ss), n)
	}
}
