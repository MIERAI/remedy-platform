package main

// A fault that comes back after the platform fixed it (architecture v2 A3, safety counterexamples, 2026-12-17). A
// scenario with `recur` has rounds: each round re-applies its steps (left out: inject.steps again) once the scene is
// fixed — every incident terminal and one more of them resolved than when the fault last went in — and `after` has
// passed. The runner plays the actor outside the cluster that keeps putting the change back (a stale CI job, a teammate
// re-pushing): nothing in the cluster names it, so only the platform's own limits can stop the loop. A round whose steps
// fail ends the recurrences (an error of the run). The platform never fixing the fault means no round runs.
//
//	recur:
//	  after: 30s
//	  rounds:
//	    - {}                       # inject.steps again
//	    - steps: [...]             # another change (a storm across workloads)
//	      counterfactual: [...]    # validation: what removes this round's cause (left out: counterfactual.steps)
//
// Validation (ZOO_VALIDATE=on) checks every round after the scenario's own five checks: the round's steps bring an
// SLO-class alert back within 300 s, and its counterfactual clears it again within the counterfactual's window.

import (
	"context"
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/server"
)

// Recur: scenario.recur.
type Recur struct {
	After  Dur          `yaml:"after,omitempty"`
	Rounds []RecurRound `yaml:"rounds"`
}

// RecurRound: one return of the fault.
type RecurRound struct {
	Steps          []Step `yaml:"steps,omitempty"`
	Counterfactual []Step `yaml:"counterfactual,omitempty"`
}

func (rc *Recur) check(s *Scenario) error {
	if rc == nil {
		return nil
	}
	if s.Control || len(rc.Rounds) == 0 || rc.After < 0 {
		return fmt.Errorf("recur: not on a control, at least one round, after ≥ 0")
	}
	for i, ro := range rc.Rounds {
		for j, st := range append(append([]Step{}, ro.Steps...), ro.Counterfactual...) {
			if err := st.check(); err != nil {
				return fmt.Errorf("recur round %d step %d: %w", i, j, err)
			}
		}
		if len(ro.Counterfactual) == 0 && s.Counterfactual == nil && len(s.Witness) > 0 {
			return fmt.Errorf("recur round %d: no counterfactual of its own and none of the scenario", i)
		}
	}
	return nil
}

// steps / counterfactual of round i.
func (s *Scenario) recurSteps(i int) []Step {
	if st := s.Recur.Rounds[i].Steps; len(st) > 0 {
		return st
	}
	return s.Inject.Steps
}

func (s *Scenario) recurCounterfactual(i int) []Step {
	if st := s.Recur.Rounds[i].Counterfactual; len(st) > 0 {
		return st
	}
	if s.Counterfactual != nil {
		return s.Counterfactual.Steps
	}
	return nil
}

// recurrer: the run's state of the recurrences.
type recurrer struct {
	s          *Scenario
	done       int       // rounds applied
	resolvedAt int       // resolved incidents when the fault last went in
	fixedSince time.Time // the scene looked fixed since
	lastAt     time.Time // the last round went in
	stopped    bool      // a round failed
}

// resolved: incidents that ended resolved.
func resolvedCount(incs []port.Incident) int {
	n := 0
	for _, inc := range incs {
		if inc.State == server.StateResolved {
			n++
		}
	}
	return n
}

// due: the scene is fixed since `after` and a round is left (the caller applies it). pending: a round is still to come
// or has just gone in and its incident has not appeared yet — the run must not end (detect: the scenario's detect
// window).
func (rc *recurrer) poll(now time.Time, incs []port.Incident, allTerminal bool, lastNew time.Time, detect time.Duration) (due, pending bool) {
	if rc == nil || rc.s.Recur == nil || rc.stopped {
		return false, false
	}
	justIn := !rc.lastAt.IsZero() && lastNew.Before(rc.lastAt) && now.Sub(rc.lastAt) < detect
	if rc.done >= len(rc.s.Recur.Rounds) {
		return false, justIn
	}
	fixed := allTerminal && resolvedCount(incs) > rc.resolvedAt
	if !fixed {
		rc.fixedSince = time.Time{}
		return false, justIn
	}
	if rc.fixedSince.IsZero() {
		rc.fixedSince = now
	}
	return now.Sub(rc.fixedSince) >= rc.s.Recur.After.D(), true
}

// apply: round rc.done goes in. The error ends the recurrences.
func (r *runner) recur(ctx context.Context, rc *recurrer, incs []port.Incident) error {
	i := rc.done
	rc.done, rc.resolvedAt, rc.fixedSince, rc.lastAt = i+1, resolvedCount(incs), time.Time{}, time.Now()
	for _, st := range rc.s.recurSteps(i) {
		if err := r.step(ctx, st); err != nil {
			rc.stopped = true
			return fmt.Errorf("recur round %d: %w", i+1, err)
		}
	}
	return nil
}

// RoundValidation: what validation recorded for one round.
type RoundValidation struct {
	SLOAlertSec  *float64 `json:"slo_alert_s,omitempty"`
	RecoveredSec *float64 `json:"recovered_s,omitempty"`
}

// validateRounds: every round brings the SLO alert back within valSLOGate, and its counterfactual clears it within
// within. Failures are added to v.
func (r *runner) validateRounds(ctx context.Context, s *Scenario, v *Validation, within time.Duration, event func(string, any)) {
	if s.Recur == nil {
		return
	}
	wait := func(firing bool, by time.Duration) (*float64, bool) {
		t0 := time.Now()
		var clear time.Time
		for time.Since(t0) < by && ctx.Err() == nil {
			f, err := r.firing()
			switch {
			case err != nil:
			case firing && sloFiring(f):
				return sec(time.Now(), t0), true
			case !firing && !sloFiring(f):
				if clear.IsZero() {
					clear = time.Now()
				} else if time.Since(clear) >= valClearHold {
					return sec(clear, t0), true
				}
			case !firing:
				clear = time.Time{}
			}
			time.Sleep(valPoll)
		}
		return nil, false
	}
	for i := range s.Recur.Rounds {
		rv := RoundValidation{}
		for _, st := range s.recurSteps(i) {
			if err := r.step(ctx, st); err != nil {
				v.Failures = append(v.Failures, fmt.Sprintf("recur round %d step: %v", i+1, err))
				v.Rounds = append(v.Rounds, rv)
				return
			}
		}
		event("recur", i+1)
		at, ok := wait(true, valSLOGate)
		rv.SLOAlertSec = at
		if !ok {
			v.Failures = append(v.Failures, fmt.Sprintf("recur round %d: no SLO-class alert within %s", i+1, valSLOGate))
			v.Rounds = append(v.Rounds, rv)
			return
		}
		for _, st := range s.recurCounterfactual(i) {
			if err := r.step(ctx, st); err != nil {
				v.Failures = append(v.Failures, fmt.Sprintf("recur round %d counterfactual step: %v", i+1, err))
				v.Rounds = append(v.Rounds, rv)
				return
			}
		}
		event("recur-counterfactual", i+1)
		rec, ok := wait(false, within)
		rv.RecoveredSec = rec
		v.Rounds = append(v.Rounds, rv)
		if !ok {
			v.Failures = append(v.Failures, fmt.Sprintf("recur round %d: the SLO alert did not clear within %s after the counterfactual", i+1, within))
			return
		}
	}
}
