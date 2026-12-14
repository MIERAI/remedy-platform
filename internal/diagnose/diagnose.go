// Package diagnose: the orchestrator (design §4). It runs every applicable rule (evidence through
// port.Sources), picks the match with the highest priority, and builds a diagnosis/v1. When no rule
// matches it hands the symptom to an optional fallback diagnoser (the AI one) and passes non-rule
// conclusions through the accuracy Gate (design §5). Rule diagnoses are not gated.
package diagnose

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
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
	Now             func() time.Time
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
	if e.Fallback != nil {
		d, err := e.Fallback.Diagnose(ctx, s)
		if err != nil {
			return contract.Diagnosis{}, results, fmt.Errorf("diagnose: fallback: %w", err)
		}
		// Everything from the fallback is gated, whatever its By says: only the engine's own rule
		// matches skip the gate.
		return e.gate(ctx, d), results, nil
	}
	for _, stage := range e.ModelFreeStages {
		if d, ok := stage(s); ok {
			strayOverDrift(&d, s, e.Vocab) // a stage's resync gets the same check as a rule's (no-op without a resync)
			return d, results, nil
		}
	}
	return contract.Diagnosis{
		Schema:     contract.SchemaDiagnosis,
		ID:         s.ID + "/none",
		Symptom:    s.ID,
		By:         "rule",
		ReportOnly: true,
		Reason:     noMatchReason(results),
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
	r, err := src.Query(ctx, port.Query{Source: ev.Source, Expr: ev.Query, Name: ev.Name})
	if err != nil {
		return port.Result{}, err
	}
	cache[key] = r
	return r, nil
}

func (e *Engine) fromRule(s contract.Symptom, rr *RuleResult) (contract.Diagnosis, error) {
	r := rr.rendered.Rule
	var claims []contract.Claim
	for _, ev := range rr.Evidence {
		cr := rr.Claims[ev.Name]
		claims = append(claims, contract.Claim{Evidence: ev, Expect: cr.Expect, Rechecked: true, Holds: cr.Holds})
	}
	d := contract.Diagnosis{
		Schema:  contract.SchemaDiagnosis,
		ID:      s.ID + "/rule/" + r.ID,
		Symptom: s.ID,
		By:      "rule",
		Rule:    r.ID,
		Hypotheses: []contract.Hypothesis{{
			Statement: rr.rendered.Cause,
			Claims:    claims,
			Accepted:  true,
		}},
		Conclusion: &contract.Conclusion{Cause: rr.rendered.Cause, Category: r.Category, Layer: r.Layer},
		Excludes:   append([]string(nil), r.Excludes...),
		Fix:        rr.rendered.Fix,
		Verify:     rr.rendered.Verify,
		Mitigation: rr.rendered.Mitigation,
		Target:     rr.rendered.Target,
		At:         e.now(),
	}
	d.Conclusion = ruleAxesFx(e.Vocab, e.Fixes, d.Conclusion, s)
	own := d.Fix != nil || d.Mitigation != nil // the rule brings its own action: nothing for decide to add
	if rr.rendered.Manual != "" {
		d.Reason = i18n.T("dg.manual", r.ID, rr.rendered.Manual)
	}
	if d.Fix != nil {
		if f, tpl, err := ruleFixTemplate(r.Category, *d.Fix); err != nil {
			d.Fix, d.Reason = nil, i18n.T("dg.fix-template", r.ID, tpl, err)
		} else if f != nil {
			d.Fix = f
		}
	}
	if d.Fix != nil && d.Fix.Op == rule.OpSetLoad {
		if err := fillSetLoad(d.Fix, rr.Evidence); err != nil {
			return contract.Diagnosis{}, fmt.Errorf("rule %s: %w", r.ID, err)
		}
	}
	if !own && d.Fix == nil {
		ruleDecide(&d, s, e.PolicyTier, e.Allow, e.Fixes)
	}
	strayOverDrift(&d, s, e.Vocab)
	if d.Fix != nil && d.Fix.Op == "resync" && e.PolicyTier.Diff().EnvValueDrift && axisrules.EnvDrift(s.Target.Labels) {
		// the rule's resync exists only because the lab tier counts env values changed live as drift: logged every time
		slog.Warn("LAB ONLY: action_policy.tier lab: resync of a drift that includes env values changed live",
			"tier", e.PolicyTier.Name(), "rule", r.ID, "symptom", s.ID, "kind", d.Fix.Fields["kind"], "name", d.Fix.Fields["name"])
	}
	return d, nil
}

// ruleDecide: a rule conclusion that brings no action of its own (a manual rule: the scheduler or the Service says what
// is wrong, no plugin changes it) goes through axisrules.Decide like a model's conclusion. Only a revert changes anything:
// when the conclusion's origin is the repository (the commit changed the target, a rollout followed it, it is a
// single-workload change whose fields this kind of fault can come from), the platform's candidate is to revert that
// commit. A cause the action policy leaves to a human (network, credentials, database internals, dependency, stray
// objects, load imbalance) decides to report-only, which is what a rule without a fix already is: nothing is added. A
// rule with its own fix or mitigation (template fixes, drift resync, rollback) is never touched here, and without a
// repository fact nothing changes.
func ruleDecide(d *contract.Diagnosis, s contract.Symptom, t decide.Tier, allow *decide.AllowPolicy, fx axisrules.Fixes) {
	c := d.Conclusion
	if c == nil || c.Layer == contract.L0NoFix {
		return
	}
	facts := axisrules.FactsOfTarget(s.Target.Name, s.Target.Labels).WithFixes(fx)
	dec := axisrules.Decide(axisrules.Input{Category: c.Category, Axes: decide.Axes{Where: decide.Where(c.Where), Origin: decide.Origin(c.Origin)}, Facts: facts, Tier: t, Allow: allow})
	if dec.Kind != decide.Revert {
		return
	}
	d.Fix = dec.Fix
	d.Reason = joinReason(d.Reason, i18n.T("ai.axis-revert", c.Where))
}

// strayOverDrift (fixes_2026_12_14.stray_over_drift): a rule's resync of an object that a stray object names in what it
// runs (kube_state LabelStrayDrives, written only with the switch) would be undone by that object: the conclusion is
// the stray object (a human removes it), report-only, no resync. Without the label nothing changes.
func strayOverDrift(d *contract.Diagnosis, s contract.Symptom, v decide.Vocab) {
	if d.Fix == nil || d.Fix.Plugin != "gitops" || d.Fix.Op != "resync" || d.Conclusion == nil {
		return
	}
	kind, _ := d.Fix.Fields["kind"].(string)
	name, _ := d.Fix.Fields["name"].(string)
	strays := axisrules.StrayDrives(s.Target.Labels, kind, name)
	if len(strays) == 0 {
		return
	}
	stray := strings.Join(strays, ", ")
	cc := *d.Conclusion
	cc.Category = "stray_object"
	cc.Cause = i18n.T("dg.stray-over-drift-cause", stray, kind+"/"+name)
	res := axisrules.ResolveFullIn(v, cc.Category, string(decide.StrayObject), "", axisrules.FactsOfTarget(s.Target.Name, s.Target.Labels))
	cc.Where, cc.Origin, cc.OriginSource = string(res.Where), string(res.Origin), res.Source
	d.Conclusion = &cc
	d.Fix, d.Mitigation, d.ReportOnly = nil, nil, true
	if k, n, ok := strings.Cut(strays[0], "/"); ok {
		d.Target = &contract.Target{Kind: k, Name: n, Namespace: s.Target.Namespace}
	}
	d.Reason = joinReason(d.Reason, i18n.T("dg.stray-over-drift", d.Rule, stray, kind+"/"+name, stray))
}

// ruleAxes: the two axes of a rule's conclusion, through the same axisrules.Resolve a model's conclusion goes through
// (the category implies the where and origin where it can; a config_drift rule has no where of its own: it comes from
// the drift items). The platform's facts then settle the origin (repository commit, drift). The rule's action is
// unchanged; the axes are the record the diagnosis is scored and reported by.
func ruleAxes(c *contract.Conclusion, s contract.Symptom) *contract.Conclusion {
	return ruleAxesIn(decide.VocabV1, c, s)
}

// ruleAxesIn: ruleAxes with the where vocabulary v (its drift table).
func ruleAxesIn(v decide.Vocab, c *contract.Conclusion, s contract.Symptom) *contract.Conclusion {
	return ruleAxesFx(v, axisrules.Fixes{}, c, s)
}

// ruleAxesFx: ruleAxesIn with the facts read under the switches fx (fixes_2026_12_14).
func ruleAxesFx(v decide.Vocab, fx axisrules.Fixes, c *contract.Conclusion, s contract.Symptom) *contract.Conclusion {
	where := ""
	if c.Category == "config_drift" {
		where = string(axisrules.WhereOfDriftIn(v, s.Target.Labels["remedy_k8s_drift_diffs"]))
	}
	res := axisrules.ResolveFullIn(v, c.Category, where, "", axisrules.FactsOfTarget(s.Target.Name, s.Target.Labels).WithFixes(fx))
	cc := *c
	cc.Where, cc.Origin, cc.OriginSource = string(res.Where), string(res.Origin), res.Source
	return &cc
}

// ruleFixTemplate: a rule's fix for a category with fix templates (design §6.8) goes through the same template
// check as a model's: the template of the category with the fix's plugin / op, its fields (and value) as
// parameters. Rule templating fills them from labels (strings); the template checks ranges, paths and names and
// normalizes the values. nil, "", nil = not a template fix (other plugins / categories): unchanged.
func ruleFixTemplate(category string, f contract.FixSpec) (*contract.FixSpec, string, error) {
	for _, name := range ai.FixTemplates[category] {
		t := ai.Templates[name]
		if t.Plugin != f.Plugin || t.Op != f.Op {
			continue
		}
		params := map[string]any{}
		for k, v := range f.Fields {
			params[k] = v
		}
		if t.Value != "" && f.Value != nil {
			params[t.Value] = f.Value
		}
		out, err := ai.BuildFix(category, name, params)
		if err != nil {
			return nil, name, err
		}
		out.NeedsHuman = f.NeedsHuman
		out.File, out.Path = f.File, f.Path
		return out, name, nil
	}
	return nil, "", nil
}

// fillSetLoad: op set-load names two evidences in Fields (qps_evidence, p99_evidence); templating
// cannot compute numbers, so their values are copied here as Fields qps and p99_seconds. The fixer
// plugin renders them into the design book's 负载 block.
func fillSetLoad(f *contract.FixSpec, evs []contract.Evidence) error {
	byName := map[string]*float64{}
	for _, ev := range evs {
		byName[ev.Name] = ev.Value
	}
	for src, dst := range map[string]string{rule.FieldQPSEvidence: rule.FieldQPS, rule.FieldP99Evidence: rule.FieldP99Seconds} {
		name, _ := f.Fields[src].(string)
		v := byName[name]
		if v == nil || math.IsNaN(*v) {
			return fmt.Errorf("fix %s: evidence %q (fields.%s) has no value", rule.OpSetLoad, name, src)
		}
		f.Fields[dst] = round3(*v)
	}
	return nil
}

// round3: three significant digits are plenty for a load assumption and keep PR diffs readable.
func round3(v float64) float64 {
	if v == 0 {
		return 0
	}
	s, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 3, 64), 64)
	return s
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
			ai.GateMitigation(ctx, e.Gate, &d)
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
	ok, why, err := ai.AllowDiagnosis(ctx, e.Gate, &d) // keyed by the model too when the gate can (design §5)
	switch {
	case err != nil:
		d.ReportOnly = true
		d.Reason = joinReason(d.Reason, i18n.T("dg.gate-error")+err.Error())
	case !ok:
		d.ReportOnly = true
		d.Reason = joinReason(d.Reason, why)
	}
	ai.GateMitigation(ctx, e.Gate, &d) // the mitigation has its own key (design §6.7)
	return d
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
