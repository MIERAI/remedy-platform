package main

import (
	"path/filepath"
	"testing"
)

func TestScenarioDir(t *testing.T) {
	for set, want := range map[string]string{
		"":                "z/scenarios",
		"main":            "z/scenarios",
		"heldout":         "z/scenarios/heldout",
		"../../q/sets/v5": "q/sets/v5",
	} {
		if got := scenarioDir("z", set); got != filepath.FromSlash(want) {
			t.Errorf("%q: %s, want %s", set, got, want)
		}
	}
}
