package diagnose

// The rule stage's own code (architecture v2: a diagnosis plugin still inside the engine's package): a matched rule
// becomes a diagnosis — its axes through the axis rules, its fix through the fix templates, set-load values from the
// evidence, a revert from decide when the rule brings no action, stray-over-drift. The engine (diagnose.go) calls
// fromRule for the winning match; extracting it into a package of its own needs the stage interface of step A1.

import (
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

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

// strayOverDrift (the stray_over_drift part): a rule's resync of an object that a stray object names in what it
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
// the drift items; a config_regression rule's comes from the repository commit's changed fields, axisrules.WhereOfCommit). The platform's facts then settle the origin (repository commit, drift). The rule's action is
// unchanged; the axes are the record the diagnosis is scored and reported by.
func ruleAxes(c *contract.Conclusion, s contract.Symptom) *contract.Conclusion {
	return ruleAxesIn(decide.VocabV1, c, s)
}

// ruleAxesIn: ruleAxes with the where vocabulary v (its drift table).
func ruleAxesIn(v decide.Vocab, c *contract.Conclusion, s contract.Symptom) *contract.Conclusion {
	return ruleAxesFx(v, axisrules.Fixes{}, c, s)
}

// ruleAxesFx: ruleAxesIn with the facts read under the switches fx (the fix parts).
func ruleAxesFx(v decide.Vocab, fx axisrules.Fixes, c *contract.Conclusion, s contract.Symptom) *contract.Conclusion {
	where := ""
	facts := axisrules.FactsOfTarget(s.Target.Name, s.Target.Labels).WithFixes(fx)
	if c.Category == "config_drift" {
		where = string(axisrules.WhereOfDriftIn(v, s.Target.Labels["remedy_k8s_drift_diffs"]))
	} else if implied, ok := axisrules.AxesOf(c.Category); ok && implied.Where == "" && implied.Origin == decide.GitopsChange {
		// config_regression names no place: the repository commit's changed fields give it, when they point to one
		where = string(facts.WhereOfCommit())
	}
	res := axisrules.ResolveFullIn(v, c.Category, where, "", facts)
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
