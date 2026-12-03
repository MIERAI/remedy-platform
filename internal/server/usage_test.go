package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

type outLedger struct{ out []contract.Outcome }

func (l *outLedger) RecordOutcome(_ context.Context, o contract.Outcome, _ *contract.Case) (port.PR, error) {
	l.out = append(l.out, o)
	return port.PR{}, nil
}
func (l *outLedger) Outcomes(context.Context, string, string, int) ([]contract.Outcome, error) {
	return l.out, nil
}

// TestUsageAcrossProcesses: the day's calls come from the ledger (closed incidents, other processes) and the store
// (in flight); per incident the most complete record counts once; other days do not count.
func TestUsageAcrossProcesses(t *testing.T) {
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	call := func(at time.Time, model string, usd float64, start bool) contract.AICall {
		return contract.AICall{At: at, Model: model, USD: usd, Start: start}
	}
	c1 := contract.CostOf([]contract.AICall{call(now, "qwen", 0, true), call(now, "qwen", 0, false), call(now, "sonnet", 0.4, true)})
	l := &outLedger{out: []contract.Outcome{
		{Incident: "a", Cost: c1},
		{Incident: "a", Track: contract.TrackMitigation, Cost: contract.CostOf(c1.Calls[:1])}, // older record of the same incident
		{Incident: "old", Cost: contract.CostOf([]contract.AICall{call(now.Add(-24*time.Hour), "sonnet", 5, true)})},
	}}
	st := newStore()
	st.inc["b"] = port.Incident{ID: "b", State: StateDiagnosed, Cost: contract.CostOf([]contract.AICall{call(now, "sonnet", 0.7, true)})}
	u, err := (&Usage{Store: st, Ledger: l}).Today(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if u.Diagnoses != 3 || u.ByModel["sonnet"].Diagnoses != 2 || u.USD < 1.09 || u.USD > 1.11 {
		t.Fatalf("%+v", u)
	}
}

type fixedUsage UsageStats

func (f fixedUsage) Today(context.Context, time.Time) (UsageStats, error) { return UsageStats(f), nil }

// TestCapsFromUsage: a fresh process (nothing in memory) still stops at max_per_day / budget_per_day.
func TestCapsFromUsage(t *testing.T) {
	f := &AIFallback{D: &ai.Diagnoser{}, MaxPerDay: 3, Usage: fixedUsage{Diagnoses: 3}}
	if _, err := f.Diagnose(context.Background(), contract.Symptom{}); err == nil || !strings.Contains(err.Error(), "额度") {
		t.Fatalf("max_per_day: %v", err)
	}
	f = &AIFallback{D: &ai.Diagnoser{}, BudgetPerDay: 2, Usage: fixedUsage{USD: 2.01}}
	if _, err := f.Diagnose(context.Background(), contract.Symptom{}); err == nil || !strings.Contains(err.Error(), "上限 $2.00") {
		t.Fatalf("budget: %v", err)
	}
}

type budgetModel struct {
	spent, budget float64
}

func (b *budgetModel) ID() string                                       { return "sonnet" }
func (b *budgetModel) Complete(context.Context, string) (string, error) { return "", nil }
func (b *budgetModel) Spent() float64                                   { return b.spent }
func (b *budgetModel) SetBudget(v float64)                              { b.budget = v }

// TestEscalationBudget: the escalation starts only with the reserve left and caps the model's process budget at
// what is left of the day.
func TestEscalationBudget(t *testing.T) {
	m := &budgetModel{spent: 0.3}
	f := &AIFallback{Escalate: &ai.Diagnoser{Model: m}, EscalateBudgetPerDay: 2, Usage: fixedUsage{}}
	f.usage = UsageStats{ByModel: map[string]ModelUsage{"sonnet": {Diagnoses: 2, USD: 1.2}}}
	if why := f.admitEscalation(); why != "" {
		t.Fatal(why)
	}
	if m.budget < 1.09 || m.budget > 1.11 { // 0.3 spent in-process + 0.8 left of the day
		t.Fatalf("process budget %v", m.budget)
	}
	f.usage = UsageStats{ByModel: map[string]ModelUsage{"sonnet": {Diagnoses: 3, USD: 1.7}}}
	if why := f.admitEscalation(); !strings.Contains(why, "预算") {
		t.Fatalf("0.3 left < reserve 0.5: %q", why)
	}
}
