// Package diagnose: the orchestrator (design §4). It runs every applicable rule (evidence through
// port.Sources), picks the match with the highest priority, and builds a diagnosis/v1. When no rule
// matches it hands the symptom to an optional fallback diagnoser (the AI one) and passes non-rule
// conclusions through the accuracy Gate (design §5). Rule diagnoses are not gated.
package diagnose

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/supervise"
)

// Gate decides whether a non-rule diagnosis of a category / layer may lead to a PR (design §5:
// accuracy ≥ 90% over the last 30, at least 20 samples). reason explains a refusal.
type Gate interface {
	Allow(ctx context.Context, category string, layer contract.Layer, by string) (bool, string, error)
}

// Engine implements port.Diagnoser.
type Engine struct {
	Rules    *rule.Set
	Sources  port.Sources
	Fallback port.Diagnoser // optional (AI); nil = no fallback
	Gate     Gate           // optional; nil = every non-rule conclusion is report-only
	// PolicyTier: the action policy tier ("" = default; decide.Tier), set only by a server whose configuration passed
	// its checks.
	PolicyTier decide.Tier
	// Allow: the operator's allow-list of actions (action_policy.allow; nil = off). Read by the revert a rule without
	// a fix of its own may get (ruleDecide). A rule's own fix is checked by the server after the diagnosis
	// (decide.AllowPolicy.Final), with every other change, not here.
	Allow *decide.AllowPolicy
	// Vocab: the where vocabulary ("" = as it has been). decide.VocabV02: a config_drift rule's where comes from the one
	// drift table (axisrules.WhereOfDriftIn).
	Vocab decide.Vocab
	// Fixes: the switches of fixes_2026_12_14 the rule conclusions' facts are read under (axisrules.Facts.WithFixes; zero =
	// as before).
	Fixes axisrules.Fixes
	// ModelFreeStages: model-free stages consulted in order when no rule matched and there is no fallback (e.g.
	// dep_localization: deploc.Stage.Conclude); the first that returns ok wins; when all abstain the diagnosis is
	// "no conclusion" as before. nil / empty = off.
	ModelFreeStages []func(contract.Symptom) (contract.Diagnosis, bool)
	// StageNames: the names of ModelFreeStages in order (supervision faults and logs; missing = stage<n>).
	StageNames []string
	// Timeouts: the supervision bounds of the plugin calls (internal/supervise; nil = the defaults).
	Timeouts supervise.Timeouts
	Now      func() time.Time
}

var _ port.Diagnoser = (*Engine)(nil)

// RuleResult: what happened to one rule for one symptom (for `remedy diagnose`, case tests, logs).
type RuleResult struct {
	Rule       string
	Priority   int
	Applicable bool
	Matched    bool
	Reason     string // not applicable / render error / missing evidence / condition false
	Evidence   []contract.Evidence
	Claims     map[string]rule.ClaimResult
	rendered   rule.Rendered
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now().UTC()
}

// Diagnose implements port.Diagnoser.
func (e *Engine) Diagnose(ctx context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	d, _, err := e.Trace(ctx, s)
	return d, err
}

// Trace is Diagnose plus the per-rule results. A source error aborts (the caller retries): a rule
// never silently "does not match" because a query failed. A template error (e.g. a label the context
// providers did not set) only disqualifies that rule, with the reason recorded.
func (e *Engine) Trace(ctx context.Context, s contract.Symptom) (contract.Diagnosis, []RuleResult, error) {
	if e.Rules == nil {
		return contract.Diagnosis{}, nil, errors.New("diagnose: no rule set")
	}
	labels := rule.NewVars(s).Labels()
	cache := map[[2]string]port.Result{}
	var results []RuleResult
	for _, r := range e.Rules.Rules {
		rr := RuleResult{Rule: r.ID, Priority: r.Priority}
		if !r.Applies(s) {
			rr.Reason = i18n.T("dg.not-applicable")
			results = append(results, rr)
			continue
		}
		rr.Applicable = true
		rendered, err := r.Render(s)
		if err != nil {
			rr.Reason = i18n.T("dg.template-error") + err.Error()
			results = append(results, rr)
			continue
		}
		rr.rendered = rendered
		values := map[string]*float64{}
		for _, ev := range rendered.Evidence {
			res, err := e.query(ctx, cache, ev)
			if err != nil {
				return contract.Diagnosis{}, results, fmt.Errorf("rule %s: evidence %s: %w", r.ID, ev.Name, err)
			}
			values[ev.Name] = res.Value
			rr.Evidence = append(rr.Evidence, contract.Evidence{
				Name: ev.Name, Source: ev.Source, Query: ev.Query, Window: ev.Window,
				Value: res.Value, Text: res.Text, At: e.now(),
			})
		}
		m := r.Eval(values, labels)
		rr.Matched, rr.Reason, rr.Claims = m.Matched, m.Reason, m.Claims
		results = append(results, rr)
	}

	var matched []*RuleResult
	for i := range results {
		if results[i].Matched {
			matched = append(matched, &results[i])
		}
	}
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].Priority > matched[j].Priority })
	if len(matched) > 1 && matched[0].Priority == matched[1].Priority {
		var ids []string
		for _, m := range matched {
			if m.Priority == matched[0].Priority {
				ids = append(ids, m.Rule)
			}
		}
		return contract.Diagnosis{}, results, fmt.Errorf("diagnose: rules %s matched with the same priority %d (rule-set error; see `remedy rule lint`)",
			strings.Join(ids, ", "), matched[0].Priority)
	}
	if len(matched) > 0 {
		d, err := e.fromRule(s, matched[0])
		return d, results, err
	}
	var abstained string // the AI fallback crashed or hung: it abstains, the model-free stages go on (design §6.28)
	if e.Fallback != nil {
		d, err := supervise.Call(ctx, supervise.AI, "fallback", e.Timeouts.Of(supervise.AI), func(ctx context.Context) (contract.Diagnosis, error) {
			return e.Fallback.Diagnose(ctx, s)
		})
		var f *supervise.Fault
		switch {
		case errors.As(err, &f) && f.Cause != supervise.Cancelled:
			abstained = i18n.T("dg.abstained", f.Error())
		case err != nil:
			return contract.Diagnosis{}, results, fmt.Errorf("diagnose: fallback: %w", err)
		default:
			// Everything from the fallback is gated, whatever its By says: only the engine's own rule
			// matches skip the gate.
			return e.gate(ctx, d), results, nil
		}
	}
	for i, stage := range e.ModelFreeStages {
		name := fmt.Sprintf("stage%d", i+1)
		if i < len(e.StageNames) {
			name = e.StageNames[i]
		}
		type verdict struct {
			d  contract.Diagnosis
			ok bool
		}
		// a stage has no context of its own: only its bound ends it, never the pass's cancellation (as before)
		v, err := supervise.Call(context.WithoutCancel(ctx), supervise.Stage, name, e.Timeouts.Of(supervise.Stage), func(context.Context) (verdict, error) {
			d, ok := stage(s)
			return verdict{d, ok}, nil
		})
		if d, ok := v.d, v.ok && err == nil; ok { // a fault: the stage abstains
			strayOverDrift(&d, s, e.Vocab) // a stage's resync gets the same check as a rule's (no-op without a resync)
			return d, results, nil
		}
	}
	reason := noMatchReason(results)
	if abstained != "" {
		reason = joinReason(reason, abstained)
	}
	return contract.Diagnosis{
		Schema:     contract.SchemaDiagnosis,
		ID:         s.ID + "/none",
		Symptom:    s.ID,
		By:         "rule",
		ReportOnly: true,
		Reason:     reason,
		At:         e.now(),
	}, results, nil
}

func (e *Engine) query(ctx context.Context, cache map[[2]string]port.Result, ev contract.RuleEvidence) (port.Result, error) {
	if ev.Source == rule.SourceLiteral {
		q := strings.TrimSpace(ev.Query)
		if q == "" {
			return port.Result{}, nil // missing: the rule will not match
		}
		v, err := strconv.ParseFloat(q, 64)
		if err != nil {
			return port.Result{Text: q}, nil // not a number: missing for match, kept as text
		}
		return port.Result{Value: &v, Series: 1}, nil
	}
	key := [2]string{ev.Source, ev.Query}
	if r, ok := cache[key]; ok {
		return r, nil
	}
	if e.Sources == nil {
		return port.Result{}, fmt.Errorf("no sources configured")
	}
	src, ok := e.Sources.Get(ev.Source)
	if !ok {
		return port.Result{}, fmt.Errorf("unknown source %q", ev.Source)
	}
	// a crash or hang is an error of this source: the diagnosis is retried, as on any query error
	r, err := supervise.Call(ctx, supervise.Source, ev.Source, e.Timeouts.Of(supervise.Source), func(ctx context.Context) (port.Result, error) {
		return src.Query(ctx, port.Query{Source: ev.Source, Expr: ev.Query, Name: ev.Name})
	})
	if err != nil {
		return port.Result{}, err
	}
	cache[key] = r
	return r, nil
}

func (e *Engine) gate(ctx context.Context, d contract.Diagnosis) contract.Diagnosis {
	if d.Conclusion == nil {
		d.ReportOnly, d.Mitigation = true, nil // nothing verified: nothing to mitigate either
		return d
	}
	if d.ReportOnly {
		if e.Gate == nil {
			if m := d.Mitigation; m != nil && !m.ReportOnly {
				m.ReportOnly, m.Reason = true, i18n.T("dg.no-gate-mit")
			}
		} else {
			e.gateMitigation(ctx, &d)
		}
		return d
	}
	if e.Gate == nil {
		d.ReportOnly = true
		d.Reason = joinReason(d.Reason, i18n.T("dg.no-gate"))
		if m := d.Mitigation; m != nil && !m.ReportOnly {
			m.ReportOnly, m.Reason = true, i18n.T("dg.no-gate-mit")
		}
		return d
	}
	type answer struct {
		ok  bool
		why string
	}
	a, err := supervise.Call(ctx, supervise.Gate, "diagnosis", e.Timeouts.Of(supervise.Gate), func(ctx context.Context) (answer, error) {
		dc := d
		ok, why, err := ai.AllowDiagnosis(ctx, e.Gate, &dc) // keyed by the model too when the gate can (design §5)
		return answer{ok, why}, err
	})
	ok, why := a.ok, a.why // a crash or hang is a gate error: report only
	switch {
	case err != nil:
		d.ReportOnly = true
		d.Reason = joinReason(d.Reason, i18n.T("dg.gate-error")+err.Error())
	case !ok:
		d.ReportOnly = true
		d.Reason = joinReason(d.Reason, why)
	}
	e.gateMitigation(ctx, &d) // the mitigation has its own key (design §6.7)
	return d
}

// gateMitigation: ai.GateMitigation supervised, on a copy of the mitigation written back in place (the AI run shares
// the pointer); a crash or hang is a gate error: the mitigation is report only.
func (e *Engine) gateMitigation(ctx context.Context, d *contract.Diagnosis) {
	if d.Mitigation == nil || d.Mitigation.ReportOnly {
		return
	}
	m, err := supervise.Call(ctx, supervise.Gate, "mitigation", e.Timeouts.Of(supervise.Gate), func(ctx context.Context) (contract.Mitigation, error) {
		dc, mc := *d, *d.Mitigation
		dc.Mitigation = &mc
		ai.GateMitigation(ctx, e.Gate, &dc)
		return mc, nil
	})
	if err != nil {
		m = *d.Mitigation
		m.ReportOnly, m.Reason = true, i18n.T("aimit.gate-error")+err.Error()
	}
	*d.Mitigation = m
}

func joinReason(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

func noMatchReason(results []RuleResult) string {
	var parts []string
	for _, r := range results {
		if r.Applicable {
			parts = append(parts, r.Rule+": "+r.Reason)
		}
	}
	if len(parts) == 0 {
		return i18n.T("dg.no-rule")
	}
	return i18n.T("dg.no-match") + strings.Join(parts, " | ")
}
