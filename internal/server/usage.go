package server

// AI usage across processes (design §5「费用」): ai.max_per_day, ai.budget_per_day and the escalation model's
// caps count every model call of the UTC day — from the incidents in this state store (in flight) and the
// outcomes in the ledger (closed, possibly by other processes / state dirs). A `remedy once` process starts with
// nothing in memory, so in-memory counters alone let repeated once runs pass any cap.

import (
	"context"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// UsageStats: one day of model calls.
type UsageStats struct {
	Diagnoses int     // diagnosis runs started (all models)
	USD       float64 // all models
	ByModel   map[string]ModelUsage
}

type ModelUsage struct {
	Diagnoses int
	USD       float64
}

// UsageCounter: what AIFallback asks before a model run.
type UsageCounter interface {
	Today(ctx context.Context, now time.Time) (UsageStats, error)
}

// Usage: store + ledger.
type Usage struct {
	Store  port.Store
	Ledger port.Ledger // optional
}

// Today: the calls made on now's UTC day. An incident's cost is cumulative, so per incident the largest record
// (store or any of its ledger outcomes) is the most complete one.
func (u *Usage) Today(ctx context.Context, now time.Time) (UsageStats, error) {
	byInc := map[string]*contract.Cost{}
	keep := func(id string, c *contract.Cost) {
		if c == nil {
			return
		}
		if old := byInc[id]; old == nil || len(c.Calls) > len(old.Calls) {
			byInc[id] = c
		}
	}
	if u.Ledger != nil {
		os, err := u.Ledger.Outcomes(ctx, "", "", 100000)
		if err != nil {
			return UsageStats{}, err
		}
		for _, o := range os {
			keep(o.Incident, o.Cost)
		}
	}
	if u.Store != nil {
		incs, err := u.Store.ListByState(ctx, StateOpen, StateDiagnosing, StateDiagnosed, StateProposed, StatePROpen, StateMerged,
			StateVerifying, StateResolved, StateNotEffective, StateRejected, StateReportOnly, StateNoFix)
		if err != nil {
			return UsageStats{}, err
		}
		for _, inc := range incs {
			keep(inc.ID, inc.Cost)
		}
	}
	day := now.UTC().Format("2006-01-02")
	st := UsageStats{ByModel: map[string]ModelUsage{}}
	for _, c := range byInc {
		for _, call := range c.Calls {
			if call.At.UTC().Format("2006-01-02") != day {
				continue
			}
			m := st.ByModel[call.Model]
			m.USD += call.USD
			st.USD += call.USD
			if call.Start {
				m.Diagnoses++
				st.Diagnoses++
			}
			st.ByModel[call.Model] = m
		}
	}
	return st, nil
}
