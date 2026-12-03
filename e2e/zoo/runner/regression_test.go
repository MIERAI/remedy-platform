package main

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/regress"
)

func TestScenarioOfRegression(t *testing.T) {
	cat, err := loadScenarios("../scenarios")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]*Scenario{}
	for _, s := range cat {
		byID[s.ID] = s
	}
	// zoo label: the catalog's current expectation wins
	f := Fixture{Schema: fixtureSchema, ID: "probe-wrong-path--x", Scenario: "probe-wrong-path",
		Expect: &regress.Expect{Category: "stale", Fix: "none", Outcome: "no-fix"},
		Label:  &regress.Label{Status: regress.StatusLabeled, Source: regress.SourceZoo, Scenario: "probe-wrong-path"}}
	s, err := scenarioOf(f, byID)
	if err != nil || s.Category != "probe_misconfiguration" || s.Expect.Fix != "gitops/set-probe" {
		t.Fatalf("%+v %v", s, err)
	}
	// human label with only a category: fix / outcome not checked
	f = Fixture{Schema: fixtureSchema, ID: "inc-1", Expect: &regress.Expect{Category: "probe_misconfiguration"},
		Label: &regress.Label{Status: regress.StatusLabeled, Source: regress.SourceHuman}}
	s, err = scenarioOf(f, byID)
	if err != nil {
		t.Fatal(err)
	}
	if !replayOK(s, IncidentResult{Correct: true, Fix: "gitops/set-resources"}, "report-only") {
		t.Error("category-only label: a right category is a hit")
	}
	if replayOK(s, IncidentResult{Correct: false}, "pr") {
		t.Error("wrong category")
	}
	// pending: not scored
	f.Label = &regress.Label{Status: regress.StatusPending}
	if f.Scored() {
		t.Error("pending scored")
	}
	if regressionID("db-down", "2026-12-01/run-4-main") != "db-down--2026-12-01-run-4-main" {
		t.Error(regressionID("db-down", "2026-12-01/run-4-main"))
	}
	if !runCopyRe.MatchString("2026-12-02-1401") || runCopyRe.MatchString("regress") || !runCopyRe.MatchString("2026-12-02") {
		t.Error("runCopyRe")
	}
}
