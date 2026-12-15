package diagnose

// The diagnosis stages this package provides to the kernel's pipeline (internal/pipeline): the rule stage, the model
// (the AI fallback) and the adapter of a model-free stage given as a function. Not the kernel: the kernel is the
// chaining (internal/pipeline) and Engine.Trace.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/pipeline"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/supervise"
)

// ruleStage: every applicable rule (evidence through the engine's sources); the match with the highest priority
// concludes; none matching abstains with the per-rule reasons. One per diagnosis: it keeps the per-rule results.
type ruleStage struct {
	e       *Engine
	mu      sync.Mutex
	results []RuleResult
}

func (*ruleStage) Name() string { return StageRules }

// Supervision: a crash or timeout of the rules ends the diagnosis (retried), as a source fault does: a rule never
// silently "does not match".
func (*ruleStage) Supervision() pipeline.Policy {
	return pipeline.Policy{Kind: supervise.Rules, FaultEnds: true, Final: true} // a rule's conclusion is never overridden
}

func (rs *ruleStage) taken() []RuleResult {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.results
}

func (rs *ruleStage) keep(results []RuleResult) {
	rs.mu.Lock()
	rs.results = results
	rs.mu.Unlock()
}

// Run: a source error aborts (the caller retries). A template error (e.g. a label the context providers did not set)
// only disqualifies that rule, with the reason recorded.
func (rs *ruleStage) Run(ctx context.Context, in pipeline.Input) (pipeline.Result, error) {
	e, s := rs.e, in.Symptom
	labels := rule.NewVars(s).Labels()
	cache := map[[2]string]port.Result{}
	var results []RuleResult
	defer func() { rs.keep(results) }()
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
				return pipeline.Result{}, fmt.Errorf("rule %s: evidence %s: %w", r.ID, ev.Name, err)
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
		return pipeline.Result{}, fmt.Errorf("diagnose: rules %s matched with the same priority %d (rule-set error; see `remedy rule lint`)",
			strings.Join(ids, ", "), matched[0].Priority)
	}
	if len(matched) > 0 {
		d, err := e.fromRule(s, matched[0])
		return pipeline.Result{Diagnosis: &d, Confidence: 1}, err // a rule's match: its claims all hold
	}
	return pipeline.Abstain(noMatchReason(results)), nil
}

// modelStage: the AI fallback. It concludes whatever it finds (its "no conclusion" too); it abstains only when it
// crashes or hangs (then the model-free stages behind it go on, design §6.28). Every conclusion is gated.
type modelStage struct{ d port.Diagnoser }

func (modelStage) Name() string { return StageModel }

func (modelStage) Supervision() pipeline.Policy {
	return pipeline.Policy{Kind: supervise.AI, Name: "fallback", Gated: true,
		FaultReasons: func(f *supervise.Fault) []string { return []string{i18n.T("dg.abstained", f.Error())} },
		Err:          func(err error) error { return fmt.Errorf("diagnose: fallback: %w", err) }}
}

func (m modelStage) Run(ctx context.Context, in pipeline.Input) (pipeline.Result, error) {
	d, err := m.d.Diagnose(ctx, in.Symptom)
	if err != nil {
		return pipeline.Result{}, err
	}
	return pipeline.Conclude(d), nil
}

// StageFunc: a model-free stage as a function: ok = a conclusion, otherwise it abstains (diffdx, peerdiff, deploc). On
// an abstention only the returned diagnosis's Reason is read: why the stage abstained (it ends up in the "no
// conclusion" diagnosis, prefixed by the stage's name).
type StageFunc = func(contract.Symptom) (contract.Diagnosis, bool)

// FuncStage: a StageFunc as a pipeline stage under name N. In memory: supervised as kind stage, only its bound ends it
// (never the pass's cancellation); a crash or timeout abstains with the fault as its reason. A conclusion's resync gets the same stray-over-drift
// check as a rule's (Vocab: the engine's).
type FuncStage struct {
	N     string
	F     StageFunc
	Vocab decide.Vocab
}

func (f FuncStage) Name() string { return f.N }

func (FuncStage) Supervision() pipeline.Policy {
	return pipeline.Policy{Kind: supervise.Stage, Detached: true,
		FaultReasons: func(f *supervise.Fault) []string { return []string{i18n.T("dg.stage-fault", f.Error())} }}
}

func (f FuncStage) Run(_ context.Context, in pipeline.Input) (pipeline.Result, error) {
	d, ok := f.F(in.Symptom)
	if !ok {
		if d.Reason == "" {
			return pipeline.Abstain(i18n.T("dg.stage-no-reason")), nil
		}
		return pipeline.Abstain(d.Reason), nil
	}
	strayOverDrift(&d, in.Symptom, f.Vocab) // no-op without a resync
	return pipeline.Conclude(d), nil
}
