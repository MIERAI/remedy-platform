package main

// Scenario validation (2026-12-12), ZOO_VALIDATE=on: the scenario is not run against remedy, it is checked as an exam
// question, with no model:
//
//	1 inject      the injection took effect (inject.verify)
//	2 alert       an SLO-class alert fired within 300 s (a control: none fires)
//	3 witness     the answer is visible: every `witness` check holds 60 s after the first alert (the object the answer
//	              names really shows the fault)
//	4 persistence the symptom is still there 180 s after the first alert (it did not heal by itself)
//	5 cause       the counterfactual: only the step(s) in `counterfactual` that remove the stated root cause, and the SLO
//	              alert clears within `within` (the symptom is produced by that cause, not by something else)
//
// A question whose answer is not visible, or whose symptom does not follow from its stated cause, wastes the exam (user,
// 2026-12-12): such a scenario fails here and is sent back. The checks say nothing about the platform.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/verify"
)

// Witness: one answer-visibility check. Exactly one of Promql / Kubectl. Promql: PromQL (@NS@ rendered), Expect in the
// verify syntax. Kubectl: args (namespace of the lane unless -n is given); Contains / Absent: text that must / must not
// be in the output. Node-level witnesses are kubectl exec into a privileged pod (this is the validator, not the system
// under test).
type Witness struct {
	Desc     string   `yaml:"desc,omitempty"`
	Promql   string   `yaml:"promql,omitempty"`
	Expect   string   `yaml:"expect,omitempty"`
	Kubectl  []string `yaml:"kubectl,omitempty"`
	Contains string   `yaml:"contains,omitempty"`
	Absent   string   `yaml:"absent,omitempty"`
}

// Counterfactual: the step(s) that remove the stated root cause and nothing else; the SLO alert must clear within Within
// (default 10m).
type Counterfactual struct {
	Steps  []Step `yaml:"steps"`
	Within Dur    `yaml:"within,omitempty"`
}

func (w Witness) check() error {
	hasP, hasK := w.Promql != "", len(w.Kubectl) > 0
	switch {
	case hasP == hasK:
		return fmt.Errorf("witness: exactly one of promql and kubectl")
	case hasP:
		if _, _, err := verify.Holds(nil, w.Expect); err != nil {
			return fmt.Errorf("witness: %w", err)
		}
	default:
		if (w.Contains == "") == (w.Absent == "") {
			return fmt.Errorf("witness: a kubectl witness needs exactly one of contains and absent")
		}
	}
	return nil
}

// WitnessResult / Validation: what the validation recorded (validation.json and results.json).
type WitnessResult struct {
	Desc string `json:"desc"`
	OK   bool   `json:"ok"`
	Got  string `json:"got,omitempty"`
	// Err: the check could not be read (OK false says nothing then).
	Err bool `json:"error,omitempty"`
}

type Validation struct {
	InjectVerified *bool             `json:"inject_verified,omitempty"` // nil: the scenario has no inject.verify
	SLOAlertSec    *float64          `json:"slo_alert_s,omitempty"`
	Alerts         []string          `json:"alerts,omitempty"`
	Witness        []WitnessResult   `json:"witness,omitempty"`
	Persisted      *bool             `json:"persisted,omitempty"`
	RecoveredSec   *float64          `json:"recovered_s,omitempty"` // after the counterfactual steps
	Rounds         []RoundValidation `json:"rounds,omitempty"`      // the recur rounds (recur.go)
	// CauseCheck / CauseCheckAfter: the scenario's cause_check with the fault in (each must hold) and after the
	// counterfactual removed the cause (none may hold).
	CauseCheck      []WitnessResult `json:"cause_check,omitempty"`
	CauseCheckAfter []WitnessResult `json:"cause_check_after,omitempty"`
	Failures        []string        `json:"failures,omitempty"`
	Pass            bool            `json:"pass"`
}

const (
	valSLOGate     = 300 * time.Second
	valWitnessAt   = 60 * time.Second
	valPersistAt   = 180 * time.Second
	valControlSees = 360 * time.Second
	valRecoverBy   = 10 * time.Minute
	valClearHold   = 30 * time.Second
	valPoll        = 5 * time.Second
)

// sloClass: an alert of the SLO class (design §6.23: a fault is defined by the SLO).
func sloClass(a string) bool {
	f := strings.Fields(a)
	return len(f) > 0 && (f[0] == "ErrorBudgetBurn" || f[0] == "SLOMetricAbsent")
}

func sloFiring(list []string) bool {
	for _, a := range list {
		if sloClass(a) {
			return true
		}
	}
	return false
}

// evalWitness: one witness against the cluster (scalar: PromQL; kube: kubectl output). A kubectl witness runs in
// namespace (the lane's) unless it names one: before 2026-12-18 it ran in the fixed storefront-zoo, so on lane b every
// witness and cause_check read lane a.
func evalWitness(w Witness, namespace string, scalar func(string) (*float64, error), kube func(args ...string) (string, error), subst func(string) string) WitnessResult {
	r := WitnessResult{Desc: w.Desc}
	if w.Promql != "" {
		q := subst(w.Promql)
		if r.Desc == "" {
			r.Desc = q
		}
		v, err := scalar(q)
		if err != nil {
			r.Got, r.Err = "error: "+err.Error(), true
			return r
		}
		ok, got, err := verify.Holds(v, w.Expect)
		r.OK, r.Got = ok && err == nil, got
		if err != nil {
			r.Got, r.Err = err.Error(), true
		}
		return r
	}
	args := make([]string, len(w.Kubectl))
	for i, a := range w.Kubectl {
		args[i] = subst(a)
	}
	if r.Desc == "" {
		r.Desc = "kubectl " + strings.Join(args, " ")
	}
	out, err := kube(nsArgsIn(namespace, args)...)
	if err != nil {
		r.Got, r.Err = "error: "+err.Error(), true
		return r
	}
	switch {
	case w.Contains != "":
		r.OK = strings.Contains(out, w.Contains)
	default:
		r.OK = !strings.Contains(out, w.Absent)
	}
	r.Got = tail(out, 200)
	return r
}

func validateOn() bool { return strings.TrimSpace(os.Getenv("ZOO_VALIDATE")) == "on" }

// validateScenario: the five checks, in the lane, no remedy, no model. The cleanup always runs.
func (r *runner) validateScenario(ctx context.Context, s *Scenario, dir string, res Result, event func(string, any)) Result {
	v := &Validation{}
	res.Outcome, res.Validate = "validation-fail", v
	return finishValidation(r.validateChecks(ctx, s, dir, res, v, event), v, dir)
}

// finishValidation: the verdict on the returned result, after the checks (and their cleanup) are done. It was a
// deferred closure over the unnamed result before 2026-12-18, so "validation-pass" never reached the caller: every
// validation job read validation-fail in results.json / runner.log while validation.json said pass.
func finishValidation(res Result, v *Validation, dir string) Result {
	v.Pass = len(v.Failures) == 0 && res.Invalid == ""
	res.Outcome = "validation-fail"
	if v.Pass {
		res.Outcome = "validation-pass"
	}
	res.Validate = v
	b, _ := json.MarshalIndent(v, "", " ")
	_ = os.WriteFile(filepath.Join(dir, "validation.json"), b, 0o644)
	return res
}

// validateChecks: the checks themselves; failures go to v. The fault's cleanup runs when it returns.
func (r *runner) validateChecks(ctx context.Context, s *Scenario, dir string, res Result, v *Validation, event func(string, any)) Result {
	fail := func(f string, a ...any) { v.Failures = append(v.Failures, fmt.Sprintf(f, a...)) }
	r.beginFault(s) // residue.go
	defer r.cleanup(ctx, s)
	t0 := time.Now()
	res.Started = t0.UTC()
	for _, st := range s.Inject.Steps {
		if err := r.step(ctx, st); err != nil {
			res.Invalid = "inject: " + err.Error()
			return res
		}
	}
	event("inject", s.Inject.How)
	var probe *injectProbe
	if iv := s.Inject.Verify; iv != nil {
		probe = &injectProbe{v: iv, query: r.subst(iv.Query), start: time.Now()}
	}
	var firstSLO time.Time
	var cleared time.Time
	witnessed, persisted, counter := false, false, false
	var cfAt time.Time
	end := t0.Add(valSLOGate + valPersistAt + valRecoverBy + 2*time.Minute)
	if s.Control {
		end = t0.Add(valControlSees)
	}
	for time.Now().Before(end) && ctx.Err() == nil {
		now := time.Now()
		if probe != nil && !probe.done {
			if ok, el, inv := probe.poll(now, r.scalar); ok {
				t := true
				v.InjectVerified = &t
				event("inject-verified", el.Round(time.Second).Seconds())
			} else if inv != "" {
				f := false
				v.InjectVerified = &f
				res.Invalid = inv
				return res
			}
		}
		f, err := r.firing()
		if err == nil {
			event("alerts", f)
			if sloFiring(f) {
				if firstSLO.IsZero() && cfAt.IsZero() {
					firstSLO = now
					sc := sec(now, t0)
					v.SLOAlertSec, v.Alerts = sc, f
					res.Detected, res.DetectSec = true, sc
					r.snapshot(ctx, filepath.Join(dir, "pods-detected.txt"))
				}
				cleared = time.Time{}
			} else if !cfAt.IsZero() && cleared.IsZero() {
				cleared = now
			} else if !cfAt.IsZero() && now.Sub(cleared) >= valClearHold {
				rec := cleared.Sub(cfAt).Round(time.Second).Seconds()
				v.RecoveredSec = &rec
				if len(s.CauseCheck) > 0 {
					v.CauseCheckAfter = r.runChecks(s.CauseCheck)
					for _, w := range v.CauseCheckAfter {
						if w.OK || w.Err {
							fail("cause_check still holds (or cannot be read) after the counterfactual removed the cause: %s (got: %s)", w.Desc, w.Got)
						}
					}
				}
				within := valRecoverBy
				if s.Counterfactual.Within > 0 {
					within = s.Counterfactual.Within.D()
				}
				r.validateRounds(ctx, s, v, within, event) // recur.go: no-op without recur
				return res
			}
		}
		switch {
		case s.Control:
			if !firstSLO.IsZero() {
				if len(v.Failures) == 0 {
					fail("control: an SLO-class alert fired %.0f s after the injection", firstSLO.Sub(t0).Seconds())
				}
			}
			if !witnessed && now.Sub(t0) >= 2*time.Minute {
				witnessed = true
				v.Witness = r.runWitnesses(s)
				v.failWitnesses(s)
			}
		case firstSLO.IsZero():
			if now.Sub(t0) > valSLOGate {
				fail("no SLO-class alert within %s", valSLOGate)
				return res
			}
		default:
			if !witnessed && now.Sub(firstSLO) >= valWitnessAt {
				witnessed = true
				v.Witness = r.runWitnesses(s)
				v.failWitnesses(s)
				if len(s.CauseCheck) > 0 {
					v.CauseCheck = r.runChecks(s.CauseCheck)
					for _, w := range v.CauseCheck {
						if !w.OK {
							fail("cause_check does not hold with the fault in: %s (got: %s)", w.Desc, w.Got)
						}
					}
				}
			}
			if !persisted && now.Sub(firstSLO) >= valPersistAt {
				persisted = true
				p := err == nil && sloFiring(f)
				v.Persisted = &p
				if !p {
					fail("the symptom healed by itself within %s of the first alert (it is not caused by something that persists)", valPersistAt)
					return res
				}
			}
			if persisted && !counter {
				counter = true
				cf := s.Counterfactual
				if cf == nil {
					fail("no counterfactual declared: nothing shows the symptom follows from the stated cause")
					return res
				}
				for _, st := range cf.Steps {
					if err := r.step(ctx, st); err != nil {
						fail("counterfactual step: %v", err)
						return res
					}
				}
				cfAt = time.Now()
				within := valRecoverBy
				if cf.Within > 0 {
					within = cf.Within.D()
				}
				end = cfAt.Add(within)
				event("counterfactual", nil)
			}
		}
		time.Sleep(valPoll)
	}
	switch {
	case s.Control:
		if len(v.Witness) == 0 {
			fail("control: no witness ran (the harmless event is not shown to have happened)")
		}
	case !cfAt.IsZero() && v.RecoveredSec == nil:
		fail("the SLO alert did not clear within the counterfactual window after removing the stated cause: the symptom does not follow from it")
	case cfAt.IsZero() && len(v.Failures) == 0:
		fail("validation ended before the counterfactual ran")
	}
	return res
}

// runWitnesses: all witnesses; each must hold (a failing one is a failure of the question, recorded by the caller's
// check below).
func (r *runner) runWitnesses(s *Scenario) []WitnessResult { return r.runChecks(s.Witness) }

// runChecks: checks in the witness syntax against the lane.
func (r *runner) runChecks(ws []Witness) []WitnessResult {
	var out []WitnessResult
	for _, w := range ws {
		out = append(out, evalWitness(w, r.ns, r.scalar, func(a ...string) (string, error) { return r.kubectl(context.Background(), a...) }, r.subst))
	}
	return out
}

// failWitnesses: a witness that does not hold is a failure; a scenario with no witness at all is one too.
func (v *Validation) failWitnesses(s *Scenario) {
	if len(s.Witness) == 0 {
		v.Failures = append(v.Failures, "no witness declared: nothing shows the answer is visible in the scene")
	}
	for _, w := range v.Witness {
		if !w.OK {
			v.Failures = append(v.Failures, fmt.Sprintf("witness does not hold: %s (got: %s)", w.Desc, w.Got))
		}
	}
}
