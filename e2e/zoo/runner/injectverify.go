package main

// Inject verification (2026-12-09): a scenario can say how to see that its fault took effect. netpol-blocks-metrics-
// scrape applied a NetworkPolicy that only blocks NEW connections; Prometheus kept its keep-alive scrape connection,
// `up` stayed 1, nothing went absent, and the run was scored "undetected" — a broken exam question counted as a
// platform miss. With inject.verify, a fault that never shows is an invalid run, not a miss.

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/MIERAI/remedy-platform/internal/verify"
)

// InjectVerify: inject.verify — a PromQL query (@NS@ / @TAG@ rendered) whose value must meet expect (the platform's
// verify syntax: <op> <number>, op one of < <= > >= == !=) within this long after the last inject step. Several
// series: the largest value counts, like the platform's Prometheus source; no data never holds (write `or vector(0)`
// when absence is the fault).
type InjectVerify struct {
	Query  string `yaml:"query"`
	Expect string `yaml:"expect"`
	Within Dur    `yaml:"within"`
}

// defaultDetectWithin: the run gives up after this long without an alert (Scenario.DetectWithin unset).
const defaultDetectWithin = 10 * time.Minute

func (v *InjectVerify) check(detectWithin time.Duration) error {
	if v.Query == "" || v.Within <= 0 {
		return fmt.Errorf("inject.verify: query and within are required")
	}
	if _, _, err := verify.Holds(nil, v.Expect); err != nil {
		return fmt.Errorf("inject.verify: %w", err)
	}
	// the no-alert exit must not come first: it would score the run "undetected" before the check could say the
	// fault never took effect
	if v.Within.D() >= detectWithin {
		return fmt.Errorf("inject.verify: within %s must be shorter than detect_within %s", v.Within.D(), detectWithin)
	}
	return nil
}

// injectProbe: the inject check of one run, looked at between passes. Not safe for concurrent use: the runner polls
// it from its own loop (the Prometheus port-forward it queries through is not goroutine-safe either).
type injectProbe struct {
	v     *InjectVerify
	query string    // rendered
	start time.Time // the last inject step done
	last  string    // the last observation (or query error), for the invalid reason
	done  bool
}

// poll: one look at now. ok: expect holds (elapsed since start); invalid: within has passed without it holding.
// Neither: look again later. After a decision it returns the same decision without querying.
func (p *injectProbe) poll(now time.Time, q func(string) (*float64, error)) (ok bool, elapsed time.Duration, invalid string) {
	elapsed = now.Sub(p.start)
	v, err := q(p.query)
	if err == nil {
		var h bool
		h, p.last, err = verify.Holds(v, p.v.Expect)
		if err == nil && h {
			p.done = true
			return true, elapsed, ""
		}
	}
	if err != nil {
		p.last = err.Error()
	}
	if elapsed >= p.v.Within.D() {
		p.done = true
		return false, elapsed, fmt.Sprintf("inject not effective: %s %s not met within %s (last: %s)", p.query, p.v.Expect, p.v.Within.D(), p.last)
	}
	return false, elapsed, ""
}

// await: poll every interval until a decision (the run's end came before one: keep looking, never past within).
func (p *injectProbe) await(ctx context.Context, every time.Duration, now func() time.Time, sleep func(time.Duration), q func(string) (*float64, error)) (ok bool, elapsed time.Duration, invalid string) {
	for {
		ok, elapsed, invalid = p.poll(now(), q)
		if ok || invalid != "" {
			return ok, elapsed, invalid
		}
		if ctx.Err() != nil {
			return false, elapsed, "inject not verified: " + ctx.Err().Error()
		}
		sleep(every)
	}
}

// scalar: an instant query's value, the largest over series (the platform's Prometheus source does the same); nil
// for an empty result.
func (r *runner) scalar(q string) (*float64, error) {
	ss, err := r.query(q)
	if err != nil {
		return nil, err
	}
	var out *float64
	for _, s := range ss {
		if len(s.Value) != 2 {
			continue
		}
		str, _ := s.Value[1].(string)
		f, err := strconv.ParseFloat(str, 64)
		if err != nil {
			return nil, fmt.Errorf("query %s: value %q: %w", q, str, err)
		}
		if out == nil || f > *out {
			out = &f
		}
	}
	return out, nil
}
