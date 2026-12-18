package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestWitnessCheckNeedsExactlyOneKind(t *testing.T) {
	for name, w := range map[string]Witness{
		"neither":                 {},
		"both":                    {Promql: "up", Expect: "== 1", Kubectl: []string{"get", "pods"}},
		"promql with bad expect":  {Promql: "up", Expect: "about one"},
		"kubectl without matcher": {Kubectl: []string{"get", "pods"}},
		"kubectl with both":       {Kubectl: []string{"get", "pods"}, Contains: "a", Absent: "b"},
	} {
		if w.check() == nil {
			t.Errorf("%s must be refused", name)
		}
	}
	for name, w := range map[string]Witness{
		"promql":   {Promql: "up", Expect: "== 1"},
		"contains": {Kubectl: []string{"get", "pods"}, Contains: "Running"},
		"absent":   {Kubectl: []string{"get", "pods"}, Absent: "Error"},
	} {
		if err := w.check(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestEvalWitness(t *testing.T) {
	id := func(s string) string { return strings.ReplaceAll(s, "@NS@", "shop") }
	scalar := func(q string) (*float64, error) {
		if q != `up{namespace="shop"}` {
			return nil, fmt.Errorf("unexpected query %s", q)
		}
		return f64(0), nil
	}
	var gotArgs []string
	kube := func(a ...string) (string, error) {
		gotArgs = a
		return "pod/web Running\npod/api CrashLoopBackOff", nil
	}
	if r := evalWitness(Witness{Promql: `up{namespace="@NS@"}`, Expect: "== 0"}, "shop", scalar, kube, id); !r.OK {
		t.Errorf("a holding promql witness: %+v", r)
	}
	if r := evalWitness(Witness{Promql: `up{namespace="@NS@"}`, Expect: "== 1"}, "shop", scalar, kube, id); r.OK {
		t.Errorf("a failing promql witness: %+v", r)
	}
	if r := evalWitness(Witness{Kubectl: []string{"get", "pods"}, Contains: "CrashLoopBackOff"}, "shop", scalar, kube, id); !r.OK {
		t.Errorf("contains: %+v", r)
	}
	if len(gotArgs) < 2 || gotArgs[0] != "-n" || gotArgs[1] != "shop" {
		t.Errorf("the lane's namespace (not the fixed storefront-zoo) is added to a kubectl witness: %v", gotArgs)
	}
	evalWitness(Witness{Kubectl: []string{"-n", "monitoring", "get", "podmonitors"}, Contains: "x"}, "shop", scalar, kube, id)
	if strings.Join(gotArgs, " ") != "-n monitoring get podmonitors" {
		t.Errorf("a witness that names its namespace keeps it: %v", gotArgs)
	}
	if r := evalWitness(Witness{Kubectl: []string{"get", "pods"}, Absent: "CrashLoopBackOff"}, "shop", scalar, kube, id); r.OK {
		t.Errorf("absent: %+v", r)
	}
	bad := func(string) (*float64, error) { return nil, fmt.Errorf("prometheus down") }
	if r := evalWitness(Witness{Promql: "up", Expect: "== 0"}, "shop", bad, kube, id); r.OK || !strings.Contains(r.Got, "prometheus down") {
		t.Errorf("a query error is not a pass: %+v", r)
	}
	none := func(string) (*float64, error) { return nil, nil }
	if r := evalWitness(Witness{Promql: "up", Expect: "== 0"}, "shop", none, kube, id); r.OK {
		t.Errorf("no data never holds: %+v", r)
	}
}

func TestSLOClass(t *testing.T) {
	if !sloFiring([]string{"KubePodNotReady pod=a", "ErrorBudgetBurn slo=web-availability"}) || !sloFiring([]string{"SLOMetricAbsent slo=x"}) {
		t.Error("ErrorBudgetBurn and SLOMetricAbsent are the SLO class")
	}
	if sloFiring([]string{"KubePodCrashLooping pod=a", "CPUThrottlingHigh pod=b"}) || sloFiring(nil) {
		t.Error("cause-level alerts are not SLO-class")
	}
}

func TestFailWitnessesNeedsWitnesses(t *testing.T) {
	v := &Validation{}
	v.failWitnesses(&Scenario{})
	if len(v.Failures) != 1 || !strings.Contains(v.Failures[0], "no witness declared") {
		t.Errorf("a scenario with no witness cannot show the answer is visible: %v", v.Failures)
	}
	v = &Validation{Witness: []WitnessResult{{Desc: "a", OK: true}, {Desc: "b", OK: false, Got: "x"}}}
	v.failWitnesses(&Scenario{Witness: []Witness{{}, {}}})
	if len(v.Failures) != 1 || !strings.Contains(v.Failures[0], "witness does not hold: b") {
		t.Errorf("%v", v.Failures)
	}
}

func TestScenarioWitnessAndCounterfactualAreChecked(t *testing.T) {
	base := func() *Scenario {
		s, err := parseScenarioForTest(`
id: x
title: t
category: network_issue
target: {workload: web}
inject:
  how: h
  steps: [{kubectl: [scale, deploy/web, --replicas=0]}]
expect: {alerts: [ErrorBudgetBurn], fix: none, outcome: report-only}
timeout: 20m
witness:
  - {promql: 'up', expect: '== 0'}
counterfactual:
  steps: [{kubectl: [scale, deploy/web, --replicas=1]}]
  within: 5m
`)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := base()
	if len(s.Witness) != 1 || s.Counterfactual == nil || s.Counterfactual.Within.D().Minutes() != 5 {
		t.Fatalf("parsed: %+v", s)
	}
	s.Witness = append(s.Witness, Witness{})
	if err := s.check(); err == nil {
		t.Error("an invalid witness fails the scenario check")
	}
	s = base()
	s.Counterfactual.Steps = nil
	if err := s.check(); err == nil {
		t.Error("a counterfactual without steps fails the scenario check")
	}
	s = base()
	s.CauseCheck = []Witness{{Kubectl: []string{"get", "deploy", "web", "-o", "jsonpath={.spec.replicas}"}, Contains: "0"}}
	if err := s.check(); err != nil {
		t.Errorf("a valid cause_check: %v", err)
	}
	s.CauseCheck = append(s.CauseCheck, Witness{Kubectl: []string{"get", "x"}})
	if err := s.check(); err == nil {
		t.Error("an invalid cause_check fails the scenario check")
	}
	s = base()
	s.Control, s.Category, s.Accept = true, "none", nil
	s.Expect.Fix, s.Expect.Outcome, s.Counterfactual = "none", "no-incident", nil
	s.CauseCheck = []Witness{{Promql: "up", Expect: "== 0"}}
	if err := s.check(); err == nil || !strings.Contains(err.Error(), "cause_check") {
		t.Errorf("a control with a cause_check: %v", err)
	}
}

// parseScenarioForTest: a scenario as loadScenarios reads it (strict fields), without the check.
func parseScenarioForTest(body string) (*Scenario, error) {
	var s Scenario
	dec := yaml.NewDecoder(strings.NewReader(body))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return nil, err
	}
	return &s, nil
}

// The verdict reaches the returned result (2026-12-18: a deferred closure changed only its own copy, so every pass
// read validation-fail in results.json).
func TestFinishValidationOutcome(t *testing.T) {
	for _, c := range []struct {
		name     string
		failures []string
		invalid  string
		want     string
		pass     bool
	}{
		{"pass", nil, "", "validation-pass", true},
		{"failure", []string{"no SLO-class alert within 5m"}, "", "validation-fail", false},
		{"invalid", nil, "inject: boom", "validation-fail", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			v := &Validation{Failures: c.failures}
			got := finishValidation(Result{Outcome: "validation-fail", Invalid: c.invalid}, v, dir)
			if got.Outcome != c.want || v.Pass != c.pass || got.Validate != v {
				t.Fatalf("outcome=%q pass=%v validate=%p, want %q %v %p", got.Outcome, v.Pass, got.Validate, c.want, c.pass, v)
			}
			b, err := os.ReadFile(filepath.Join(dir, "validation.json"))
			if err != nil {
				t.Fatal(err)
			}
			var back Validation
			if err := json.Unmarshal(b, &back); err != nil || back.Pass != c.pass {
				t.Fatalf("validation.json pass=%v err=%v, want %v", back.Pass, err, c.pass)
			}
		})
	}
}
