package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// Escalation triggers (design §4.2): when the primary model's outcome matches one of them, the same
// symptom goes to the escalation model and its diagnosis is used.
const (
	// WhenNoConclusion: no accepted conclusion (gave up, out of turns / queries, every attempt failed the
	// re-check) or the primary model call failed.
	WhenNoConclusion = "no_conclusion"
	// WhenRecheckFailed: a claim of the hypothesis the model chose did not hold on re-check at least once
	// — even when a revised conclusion was accepted later (a model that claims what it did not see).
	WhenRecheckFailed = "recheck_failed"
	// WhenUnknown: the conclusion's category is "unknown".
	WhenUnknown = "unknown"
	// WhenLowConfidence: the model's own confidence is below MinConfidence.
	WhenLowConfidence = "low_confidence"
)

// EscalationTriggers: the allowed values of `when`, in the order they are checked.
var EscalationTriggers = []string{WhenRecheckFailed, WhenNoConclusion, WhenUnknown, WhenLowConfidence}

// DefaultMinConfidence: low_confidence's threshold when none is configured.
const DefaultMinConfidence = 0.5

// EscalationPolicy: when to escalate.
type EscalationPolicy struct {
	When          []string
	MinConfidence float64 // low_confidence threshold; 0 = DefaultMinConfidence
}

// Validate checks the trigger names.
func (p EscalationPolicy) Validate() error {
	if len(p.When) == 0 {
		return fmt.Errorf("when: name at least one of %s", strings.Join(EscalationTriggers, ", "))
	}
	for _, w := range p.When {
		if !contains(EscalationTriggers, w) {
			return fmt.Errorf("when: %q (allowed: %s)", w, strings.Join(EscalationTriggers, ", "))
		}
	}
	if p.MinConfidence < 0 || p.MinConfidence > 1 {
		return fmt.Errorf("min_confidence %v: want 0..1", p.MinConfidence)
	}
	return nil
}

// Match returns the first trigger the primary's run matches and why (Chinese), or "" when the
// primary's diagnosis stands. err is the primary run's error: a failed model call counts as no
// conclusion, a cancelled context never escalates.
func (p EscalationPolicy) Match(r *Run, err error) (trigger, why string) {
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return "", ""
	}
	on := func(t string) bool { return contains(p.When, t) }
	var d contract.Diagnosis
	if r != nil {
		d = r.Diagnosis
	}
	if on(WhenRecheckFailed) && r != nil {
		n := 0
		for _, f := range r.RecheckFailures {
			if f.Chosen {
				n++
			}
		}
		if n > 0 {
			return WhenRecheckFailed, i18n.T("esc.recheck", n)
		}
	}
	if on(WhenNoConclusion) && (err != nil || d.Conclusion == nil) {
		if err != nil {
			return WhenNoConclusion, i18n.T("esc.primary-failed") + truncate(err.Error(), 200)
		}
		return WhenNoConclusion, i18n.T("esc.no-conclusion") + truncate(orStr(d.Reason, i18n.T("esc.no-reason")), 200)
	}
	c := d.Conclusion
	if c == nil {
		return "", ""
	}
	if on(WhenUnknown) && c.Category == "unknown" {
		return WhenUnknown, i18n.T("esc.unknown")
	}
	min := p.MinConfidence
	if min == 0 {
		min = DefaultMinConfidence
	}
	if on(WhenLowConfidence) && c.Confidence < min {
		return WhenLowConfidence, i18n.T("esc.low-confidence", c.Confidence, min)
	}
	return "", ""
}

// Escalation: what happened between the primary model and the escalation model, kept on the final
// Run (so the report and .ai.json show both runs).
type Escalation struct {
	Trigger string `json:"trigger"`           // the `when` value that matched
	Reason  string `json:"reason"`            // why (Chinese)
	From    string `json:"from"`              // primary model id
	To      string `json:"to"`                // escalation model id
	Skipped string `json:"skipped,omitempty"` // non-empty: the escalation did not run / failed; the primary's diagnosis stands
	// Primary: the primary model's run, when the escalation model's diagnosis replaced it.
	Primary *Run `json:"primary,omitempty"`
	// CostUSD: what the escalation model cost (also when it failed; when it succeeded this equals the
	// final run's CostUSD).
	CostUSD float64 `json:"cost_usd"`
}

// Runner: one diagnosis run (Diagnoser, Vote).
type Runner interface {
	Run(ctx context.Context, s contract.Symptom) (*Run, error)
}

// Escalator runs the primary first and, when its outcome matches the policy, the escalation diagnoser
// on the same symptom; the escalation model's diagnosis (By ai, Model = the escalation model) is then
// the result. Every claim of either model is re-checked by the platform as usual; the accuracy gate is
// applied by the caller (diagnose.Engine) and keys samples by the diagnosis's model.
type Escalator struct {
	Primary      Runner
	PrimaryModel string
	Escalate     *Diagnoser
	Policy       EscalationPolicy
	// Admit is asked right before the escalation model runs: "" = go ahead (and count it), otherwise
	// why not (per-day quota). nil = always.
	Admit func() string
}

// Run diagnoses s, escalating per the policy.
func (e *Escalator) Run(ctx context.Context, s contract.Symptom) (*Run, error) {
	primary, perr := e.Primary.Run(ctx, s)
	if e.Escalate == nil {
		return primary, perr
	}
	trigger, why := e.Policy.Match(primary, perr)
	if trigger == "" {
		return primary, perr
	}
	esc := &Escalation{Trigger: trigger, Reason: why, From: e.PrimaryModel, To: e.Escalate.Model.ID()}
	keep := func(skipped string) (*Run, error) {
		esc.Skipped = skipped
		if primary == nil {
			primary = &Run{Diagnosis: contract.Diagnosis{Schema: contract.SchemaDiagnosis, Symptom: s.ID, By: "ai", Model: e.PrimaryModel, ReportOnly: true}}
		}
		primary.Escalation = esc
		return primary, perr
	}
	if e.Admit != nil {
		if no := e.Admit(); no != "" {
			return keep(no)
		}
	}
	r, err := e.Escalate.Run(ctx, s)
	if r != nil {
		esc.CostUSD = r.CostUSD
	}
	if err != nil {
		what := i18n.T("esc.failed") + truncate(err.Error(), 200)
		if errors.Is(err, ErrBudget) {
			what = i18n.T("esc.budget-out") + truncate(err.Error(), 200)
		}
		return keep(what)
	}
	esc.Primary = primary
	r.Escalation = esc
	return r, nil
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func orStr(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
