package verify

import (
	"context"
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// Conditions: what resolved would need, evaluated once at at — the verify query's expectation, the triggering alert
// stopped (with Trigger), the workload healthy (with Health). For the fault zoo's verifier sanity check: at the
// moment before the fix went live (the no-op: the fault, untouched) the conditions must fail; when the verified fix
// was decided they must hold.
type Conditions struct {
	Symptom, Trigger, Health bool
	Note                     string
}

// All: every condition holds.
func (c Conditions) All() bool { return c.Symptom && c.Trigger && c.Health }

// ConditionsAt evaluates the incident's resolved conditions at at.
func (v *Verifier) ConditionsAt(ctx context.Context, inc port.Incident, at time.Time) (Conditions, error) {
	c := Conditions{Trigger: true, Health: true}
	if inc.Proposal == nil || inc.Proposal.Verify == nil {
		return c, fmt.Errorf("no verify spec")
	}
	spec := *inc.Proposal.Verify
	src, ok := v.Sources.Get(spec.Source)
	if !ok {
		return c, fmt.Errorf("unknown source %q", spec.Source)
	}
	res, err := src.Query(ctx, port.Query{Source: spec.Source, Expr: Template(spec.Query, inc.Symptom), At: at, Name: "verify"})
	if err != nil {
		return c, err
	}
	if c.Symptom, c.Note, err = Holds(res.Value, spec.Expect); err != nil {
		return c, err
	}
	if tq := TriggerQuery(inc.Symptom); v.Trigger && tq != "" {
		r, err := src.Query(ctx, port.Query{Source: spec.Source, Expr: tq, At: at, Name: "verify-trigger"})
		if err != nil {
			return c, err
		}
		c.Trigger = r.Value == nil || *r.Value == 0
	}
	if v.Health != nil && healthApplies(inc) {
		h := inc
		if h.LiveAt != nil && at.Before(*h.LiveAt) {
			h.LiveAt = nil // before the fix: the plain window
		}
		hr, err := v.Health.Check(ctx, src, h, at)
		if err != nil {
			return c, err
		}
		c.Health = hr.OK
		if !hr.OK {
			c.Note = joinNote(c.Note, fmt.Sprint(hr.Findings))
		}
	}
	return c, nil
}
