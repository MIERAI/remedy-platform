package main

import (
	"strings"
	"testing"
	"time"
)

// TestCatalog: every scenario of the catalog loads and passes the checks (categories in the vocabulary, gitops ops
// that exist, one action per step).
func TestCatalog(t *testing.T) {
	ss, err := loadScenarios("../scenarios")
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) < 10 {
		t.Fatalf("%d scenarios, want ≥ 10", len(ss))
	}
}

func TestScenarioCheck(t *testing.T) {
	good := func() *Scenario {
		s := &Scenario{ID: "x", Title: "x", Category: "probe_misconfiguration", Timeout: Dur(time.Minute)}
		s.Inject.Steps = []Step{{Kubectl: []string{"get", "pods"}}}
		s.Expect.Fix, s.Expect.Outcome = "gitops/set-probe", "resolved"
		return s
	}
	if err := good().check(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Scenario){
		"category": func(s *Scenario) { s.Category = "nope" },
		"accept":   func(s *Scenario) { s.Accept = []string{"db_latency"} },
		"fix op":   func(s *Scenario) { s.Expect.Fix = "gitops/set-image" },
		"outcome":  func(s *Scenario) { s.Expect.Outcome = "fixed" },
		"two":      func(s *Scenario) { s.Inject.Steps[0].Apply = "x" },
		"none":     func(s *Scenario) { s.Inject.Steps = []Step{{}} },
		"heal": func(s *Scenario) {
			s.Heal = &struct {
				After Dur    `yaml:"after"`
				Steps []Step `yaml:"steps"`
			}{}
		},
	} {
		s := good()
		mut(s)
		if err := s.check(); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestNsArgs(t *testing.T) {
	if got := strings.Join(nsArgs([]string{"scale", "deploy/x"}), " "); got != "-n storefront-zoo scale deploy/x" {
		t.Error(got)
	}
	if got := strings.Join(nsArgs([]string{"-n", "a", "get", "x"}), " "); got != "-n a get x" {
		t.Error(got)
	}
}

func TestSummaryRenders(t *testing.T) {
	v := 30.0
	run := Run{Results: []Result{
		{ID: "a", Category: "probe_misconfiguration", Detected: true, DetectSec: &v, Diagnosed: "probe_misconfiguration", DiagnosisCorrect: true,
			FixProposed: "gitops/set-probe", ExpectedFix: "gitops/set-probe", FixMatches: true, PROpened: true, Outcome: "resolved",
			ExpectedOutcome: "resolved", OutcomeMatches: true, Recovered: true},
		{ID: "b", Category: "bad_deployment", Detected: true, Incident: true, Diagnosed: "cpu_saturation", ExpectedFix: "rollback",
			Outcome: "report-only", ExpectedOutcome: "report-only", OutcomeMatches: true,
			Incidents: []IncidentResult{{ID: "inc-1", Kind: "availability-burn", Reason: "L3 只出报告"}}},
		{ID: "c", Category: "db_latency", Invalid: "reset: not quiet"},
	}}
	s := summary(run, nil)
	for _, want := range []string{"检测 2/2", "| a | probe_misconfiguration | ✅ 30s", "诊断成 cpu_saturation", "无效：reset: not quiet", "| bad_deployment | b |"} {
		if !strings.Contains(s, want) {
			t.Errorf("summary lacks %q:\n%s", want, s)
		}
	}
}

// TestDrafts: the held-out set (scenarios/heldout, run with -set heldout) and the drafts (scenarios/drafts, never
// run) keep the same format and name their source; ids are unique across all sets.
func TestDrafts(t *testing.T) {
	seen := map[string]string{}
	for _, dir := range []string{"../scenarios", "../scenarios/heldout", "../scenarios/drafts", "../scenarios/scan", "../scenarios/reset-check", "../scenarios/revert", "../scenarios/evidence"} {
		ss, err := loadScenarios(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range ss {
			if dir != "../scenarios" && s.Source == "" {
				t.Errorf("%s: a held-out scenario / draft names its source", s.ID)
			}
			if d, ok := seen[s.ID]; ok {
				t.Errorf("%s in %s and %s", s.ID, d, dir)
			}
			seen[s.ID] = dir
		}
		if len(ss) == 0 {
			t.Fatalf("%s: empty", dir)
		}
	}
}

func TestParseDeadline(t *testing.T) {
	now := time.Date(2026, 12, 3, 1, 45, 0, 0, time.Local)
	d, err := parseDeadline("08:00", now)
	if err != nil || !d.Equal(time.Date(2026, 12, 3, 8, 0, 0, 0, time.Local)) {
		t.Fatal(d, err)
	}
	if d, _ = parseDeadline("01:00", now); d.Day() != 4 {
		t.Fatal(d)
	}
	if _, err := parseDeadline("8am", now); err == nil {
		t.Fatal("bad deadline accepted")
	}
}
