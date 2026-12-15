// Package diagnose: the orchestrator (design §4). It runs every applicable rule (evidence through
// port.Sources), picks the match with the highest priority, and builds a diagnosis/v1. When no rule
// matches it hands the symptom to an optional fallback diagnoser (the AI one) and passes non-rule
// conclusions through the accuracy Gate (design §5). Rule diagnoses are not gated.
package diagnose

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/pipeline"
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
	// Fixes: the switches of the fix parts the rule conclusions' facts are read under (axisrules.Facts.WithFixes; zero =
	// as before).
	Fixes axisrules.Fixes
	// Stages: the plugin stages of the pipeline (the model-free ones: differential, peer_diff, dep_localization; e.g.
	// FuncStage), in their default order behind the rules and the model. nil / empty = none.
	Stages []pipeline.Stage
	// Pipeline: the order of the diagnosis stages by name (pipeline.diagnose: rules, model, the names of Stages); nil
	// = DefaultPipeline. A name of no stage is an error.
	Pipeline []string
	// Arbitration: how the stages' conclusions are arbitrated (pipeline.arbitration; zero = the first conclusion wins).
	// Conservative: a later stage's differing conclusion makes the diagnosis a report-only conflict (conflictOf).
	// Its Status (knowledge_runtime.shadow): a model-free conclusion of a shadow / demoted entry is an abstention.
	Arbitration pipeline.Options
	// Timeouts: the supervision bounds of the plugin calls (internal/supervise; nil = the defaults).
	Timeouts supervise.Timeouts
	// Entry: the knowledge entry behind a diagnosis ("<id>@<version>", contract 1.3; "" = none), written into
	// Diagnosis.Entry. Informational: nothing decides on it. nil = never filled.
	Entry func(contract.Diagnosis) string
	Now   func() time.Time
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
	if err == nil && e.Entry != nil {
		d.Entry = e.Entry(d)
	}
	return d, err
}

// Trace is Diagnose plus the per-rule results. The diagnosis stages run in the configured order (Pipeline; nil =
// DefaultPipeline) through the kernel's pipeline: the first that concludes wins, an abstention hands the symptom to
// the next. A model conclusion passes the accuracy gate. When every stage abstains the diagnosis is "no conclusion",
// report only, with every stage's reasons in the pipeline's order (each but the rules' prefixed by the stage's name).
// A stage error aborts (the caller retries). Under the conservative arbitration a conflict between conclusions is a
// report-only diagnosis without a conclusion (conflictOf); on agreement the first conclusion stands as it is.
func (e *Engine) Trace(ctx context.Context, s contract.Symptom) (contract.Diagnosis, []RuleResult, error) {
	if e.Rules == nil {
		return contract.Diagnosis{}, nil, errors.New("diagnose: no rule set")
	}
	rs := &ruleStage{e: e}
	stages, err := e.stages(rs)
	if err != nil {
		return contract.Diagnosis{}, nil, err
	}
	out, err := pipeline.RunWith(ctx, stages, pipeline.Input{Symptom: s}, e.Timeouts, e.Arbitration)
	results := rs.taken()
	switch {
	case err != nil:
		var d contract.Diagnosis
		if out.Result.Diagnosis != nil {
			d = *out.Result.Diagnosis
		}
		return d, results, err
	case out.Conflict:
		return e.conflictOf(s, out), results, nil
	case out.Winner != nil:
		d := *out.Result.Diagnosis
		d.Shadow = out.Shadow
		if pipeline.PolicyOf(out.Winner).Gated {
			d = e.gate(ctx, d)
		}
		return d, results, nil
	}
	reason := ""
	for _, st := range out.Steps { // in the pipeline's order; a stage's reasons are named by it (the rules' name themselves)
		for _, r := range st.Reasons {
			if st.Stage != StageRules {
				r = st.Stage + ": " + r
			}
			reason = joinReason(reason, r)
		}
	}
	if reason == "" {
		reason = noMatchReason(results)
	}
	return contract.Diagnosis{
		Schema:     contract.SchemaDiagnosis,
		ID:         s.ID + "/none",
		Symptom:    s.ID,
		By:         "rule",
		ReportOnly: true,
		Reason:     reason,
		Shadow:     out.Shadow,
		At:         e.now(),
	}, results, nil
}

// conflictOf: the diagnosis of a conflict between the stages' conclusions (conservative arbitration): report only, no
// conclusion, no fix, no mitigation, no target; every concluding stage's hypotheses, none accepted; the reason names
// each stage's cause in the pipeline's order.
func (e *Engine) conflictOf(s contract.Symptom, out pipeline.Outcome) contract.Diagnosis {
	first := out.Result.Diagnosis
	d := contract.Diagnosis{Schema: contract.SchemaDiagnosis, ID: s.ID + "/conflict", Symptom: s.ID, By: first.By,
		ReportOnly: true, Shadow: out.Shadow, At: e.now()}
	var parts []string
	add := func(stage string, c *contract.Diagnosis) {
		for _, h := range c.Hypotheses {
			h.Accepted = false
			d.Hypotheses = append(d.Hypotheses, h)
		}
		cause := i18n.T("dg.conflict-none")
		if c.Conclusion != nil {
			cause = c.Conclusion.Cause
		}
		parts = append(parts, stage+": "+cause)
	}
	add(out.Winner.Name(), first)
	for _, o := range out.Others {
		add(o.Stage, o.Result.Diagnosis)
	}
	d.Reason = i18n.T("dg.conflict", strings.Join(parts, "; "))
	return d
}

// Built-in stage names (pipeline.diagnose).
const (
	StageRules = "rules"
	StageModel = "model"
)

// DefaultPipeline: today's order — the rules; then the model when there is one; then the model-free stages in their
// own order. The model never abstains but when it crashes or hangs, so behind it the model-free stages run only when
// there is no model or it failed.
func DefaultPipeline(hasModel bool, stages []pipeline.Stage) []string {
	out := []string{StageRules}
	if hasModel {
		out = append(out, StageModel)
	}
	return append(out, pipeline.Names(stages)...)
}

// stages: the configured order over the rule stage rs, the model (Fallback) and Stages.
func (e *Engine) stages(rs *ruleStage) ([]pipeline.Stage, error) {
	avail := []pipeline.Stage{rs}
	if e.Fallback != nil {
		avail = append(avail, modelStage{e.Fallback})
	}
	avail = append(avail, e.Stages...)
	order := e.Pipeline
	if order == nil {
		order = DefaultPipeline(e.Fallback != nil, e.Stages)
	}
	return pipeline.Select(order, avail)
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
