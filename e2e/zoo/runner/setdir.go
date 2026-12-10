package main

import "path/filepath"

// scenarioDir: the scenarios of a set: main = scenarios/, another set = scenarios/<set> (heldout, or a path relative
// to scenarios/ such as a queue's copy of a set). Live runs and replays use the same catalog: a replay of a fixture
// recorded with another set found no scenario before (2026-12-09).
func scenarioDir(zoo, set string) string {
	dir := filepath.Join(zoo, "scenarios")
	if set != "" && set != "main" {
		dir = filepath.Join(dir, set)
	}
	return dir
}
