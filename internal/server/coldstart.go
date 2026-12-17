package server

// The accuracy gate's cold start (gate.cold_start, design §5「冷启动」, decided 2026-12-17; registered unverified).
//
// A freshly installed instance has an empty ledger: the gate says "too few samples" for every model conclusion, so the
// platform never opens a PR, never gets an outcome, never gets a sample. With the switch, a model conclusion the gate
// stopped ONLY for too few samples (not for low accuracy, not downgraded — a record that says it is bad gets no second
// chance) becomes a low-trust draft PR when its fix is a revert of the repository commit the platform itself found
// (target labels remedy_change_gitops = 1, remedy_repo_commit a hash; not an upstream workload's commit) with nothing for a human to
// fill, on the incident's first try. Then the kernel's safety gate (policy.Check: the op table, the allow-list, the
// repeat limit) and the proposer (op precision, at most one cold-start PR per repository per day, drafts only) still
// apply. The platform never merges. A human's merge followed by a verified cause becomes a "correct" sample (label
// source merge), a merged fix that did not resolve or regressed an "incorrect" one, a PR closed with "wrong
// diagnosis / wrong fix" an "incorrect" one (label source reject); a close without such a reason is no sample. Every
// fifth merge label is left for the human to choose (audit); more than 10% disagreement voids the category's merge
// labels (gate.MergeLabelsVoid). Outcomes carry the instance's data class and whether the lab bypass let them through;
// the gate counts only its own class and never a bypassed one.
//
// Glue only: the gate wrapper and the diagnoser wrapper below, the ledger wrapper, and Config.checkColdStart. Off (and
// gate.lab_bypass off): nothing here is installed.

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/gate"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
)

// checkColdStart: gate.cold_start needs the model (the gate judges only model conclusions), a ledger (no ledger = every
// model conclusion is report-only, there is nothing to start), revert_only_cause (a revert only when it removes just
// the cause), and it does not go with gate.lab_bypass (the bypass never lets the gate say "too few").
func (c *Config) checkColdStart() error {
	if !c.Gate.ColdStart {
		return nil
	}
	var missing []string
	if c.AI == nil {
		missing = append(missing, "an ai section")
	}
	if c.Ledger.Repo == "" {
		missing = append(missing, "ledger.repo")
	}
	if !c.ActionPolicy.RevertOnlyCause {
		missing = append(missing, "action_policy.revert_only_cause")
	}
	if len(missing) > 0 {
		return fmt.Errorf("gate.cold_start needs %s", strings.Join(missing, ", "))
	}
	if c.Gate.LabBypass {
		return fmt.Errorf("gate.cold_start and gate.lab_bypass together: the bypass lets everything through, the cold start would never apply")
	}
	return nil
}

// gateRecorder: what the gate wrappers saw during one diagnosis (the diagnoser wrapper puts it in the context).
type gateRecorder struct {
	mu   sync.Mutex
	seen []gateSeen
}

type gateSeen struct {
	category string
	layer    contract.Layer
	by       string
	model    string
	why      string // the gate's own answer
	few      bool   // the gate said "too few samples" (and no model said it is bad)
	bypass   bool   // the lab bypass turned the answer into a PR (root or mitigation)
}

type gateRecorderKey struct{}

func withGateRecorder(ctx context.Context) (context.Context, *gateRecorder) {
	r := &gateRecorder{}
	return context.WithValue(ctx, gateRecorderKey{}, r), r
}

// noteGate records s when the context carries a recorder (a nil-safe no-op otherwise).
func noteGate(ctx context.Context, s gateSeen) {
	r, _ := ctx.Value(gateRecorderKey{}).(*gateRecorder)
	if r == nil {
		return
	}
	r.mu.Lock()
	r.seen = append(r.seen, s)
	r.mu.Unlock()
}

// verdictFunc: the kind of the gate's decision (gate.Accuracy.VerdictModel).
type verdictFunc func(ctx context.Context, category string, layer contract.Layer, by, model string) (gate.Verdict, string, error)

// coldStartGate: the gate's answers unchanged; when it stops a conclusion, the kind of the decision is recorded for
// the diagnoser wrapper.
type coldStartGate struct {
	inner   diagnose.Gate
	verdict verdictFunc
}

// coldStartGate wraps g when gate.cold_start is on (g itself otherwise).
func (c *Config) coldStartGate(g diagnose.Gate, v verdictFunc) diagnose.Gate {
	if !c.Gate.ColdStart || g == nil || v == nil {
		return g
	}
	return &coldStartGate{inner: g, verdict: v}
}

func (g *coldStartGate) Allow(ctx context.Context, category string, layer contract.Layer, by string) (bool, string, error) {
	return g.AllowModel(ctx, category, layer, by, "")
}

func (g *coldStartGate) AllowModel(ctx context.Context, category string, layer contract.Layer, by, model string) (bool, string, error) {
	var ok bool
	var why string
	var err error
	if mg, isModel := g.inner.(ai.ModelGate); isModel {
		ok, why, err = mg.AllowModel(ctx, category, layer, by, model)
	} else {
		ok, why, err = g.inner.Allow(ctx, category, layer, by)
	}
	if err != nil || ok {
		return ok, why, err
	}
	v, _, verr := g.verdict(ctx, category, layer, by, model)
	few := verr == nil && v == gate.VerdictFew
	if few && model != "" {
		// keyed by the model the record is empty, but another model's record may say the category is bad
		va, _, aerr := g.verdict(ctx, category, layer, by, "")
		few = aerr == nil && va != gate.VerdictLow && va != gate.VerdictDowngraded
	}
	if few {
		noteGate(ctx, gateSeen{category: category, layer: layer, by: by, model: model, why: why, few: true})
	}
	return ok, why, err
}

func (g *coldStartGate) AllowMitigation(ctx context.Context, op, by string) (bool, string, error) {
	if mg, ok := g.inner.(ai.MitigationGate); ok {
		return mg.AllowMitigation(ctx, op, by)
	}
	return false, i18n.T("aimit.no-gate"), nil
}

func (g *coldStartGate) AllowMitigationModel(ctx context.Context, op, by, model string) (bool, string, error) {
	if mg, ok := g.inner.(ai.ModelMitigationGate); ok {
		return mg.AllowMitigationModel(ctx, op, by, model)
	}
	return g.AllowMitigation(ctx, op, by)
}

// gateTierDiagnoser: the diagnoser with a gate recorder in its context; after the diagnosis it marks how the gate let
// it through (Diagnosis.GateTier) and applies the cold start.
type gateTierDiagnoser struct {
	inner     port.Diagnoser
	coldStart bool
}

// gateTierDiagnoser wraps d when gate.cold_start or gate.lab_bypass is on (d itself otherwise).
func (c *Config) gateTierDiagnoser(d port.Diagnoser) port.Diagnoser {
	if d == nil || (!c.Gate.ColdStart && !c.Gate.LabBypass) {
		return d
	}
	return &gateTierDiagnoser{inner: d, coldStart: c.Gate.ColdStart}
}

func (g *gateTierDiagnoser) Diagnose(ctx context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	ctx, rec := withGateRecorder(ctx)
	d, err := g.inner.Diagnose(ctx, s)
	if err != nil {
		return d, err
	}
	rec.mu.Lock()
	seen := append([]gateSeen(nil), rec.seen...)
	rec.mu.Unlock()
	for _, e := range seen {
		if e.bypass {
			d.GateTier = contract.GateTierLabBypass
		}
	}
	if g.coldStart {
		applyColdStart(&d, s, seen)
	}
	return d, nil
}

// applyColdStart turns a report-only model conclusion into a cold-start one (GateTier cold_start, not report-only) when
// the gate's "too few samples" is the last word on it and its fix is the revert of the platform-found commit of the
// symptom's own workload, with no field left to a human, on the incident's first try.
func applyColdStart(d *contract.Diagnosis, s contract.Symptom, seen []gateSeen) {
	c, f := d.Conclusion, d.Fix
	if !d.ReportOnly || c == nil || f == nil || d.GateTier != "" {
		return
	}
	var e *gateSeen
	for i := len(seen) - 1; i >= 0; i-- {
		x := seen[i]
		if x.few && x.category == c.Category && x.layer == c.Layer && x.by == d.By && (x.model == "" || x.model == d.Model) {
			e = &x
			break
		}
	}
	if e == nil || e.why == "" || !strings.HasSuffix(d.Reason, e.why) {
		return // another reason made it report-only, after the gate or instead of it
	}
	if !ColdStartFix(*f, s) {
		return
	}
	d.ReportOnly, d.GateTier = false, contract.GateTierColdStart
	d.Reason = strings.TrimSuffix(d.Reason, e.why) + i18n.T("coldstart.reason", e.why)
}

// ColdStartFix: f is a change the cold start may propose for symptom s — a revert-change of the symptom's own workload
// (not redirected to an upstream workload), nothing left to a human, the platform's facts name the commit (a commit
// changed the workload and a rollout followed: remedy_change_gitops 1, remedy_repo_commit a hash), and s is the
// incident's first try.
func ColdStartFix(f contract.FixSpec, s contract.Symptom) bool {
	if f.Plugin+"/"+f.Op != propose.ColdStartOp || len(f.NeedsHuman) > 0 {
		return false
	}
	if k, _ := f.Fields["kind"].(string); k != "" {
		return false // an upstream workload's commit (axisrules.UpstreamRevertFix)
	}
	if s.Target.Labels[contract.LabelChangeGitops] != "1" { // the platform's facts (recentchange / workloadspec) on the target
		return false
	}
	if commit := s.Target.Labels[contract.LabelRepoCommit]; commit == "" || commit == "none" {
		return false
	}
	return s.Annotations[AnnotationPreviousFixes] == "" && s.Annotations[AnnotationTried] == ""
}

// gateLedger: the ledger with the cold start's outcome fields: every outcome carries the instance's data class and
// whether the lab bypass let its diagnosis through; a cold-start incident's outcome gets its label from what a human did
// with the PR (gate.MergeLabel), every AuditEvery-th merge label left for the human (audit).
type gateLedger struct {
	port.Ledger
	store     port.Store
	dataClass string
	coldStart bool
}

// gateLedger wraps l when gate.cold_start or gate.lab_bypass is on (l itself otherwise).
func (c *Config) gateLedger(l port.Ledger, st port.Store) port.Ledger {
	if l == nil || st == nil || (!c.Gate.ColdStart && !c.Gate.LabBypass) {
		return l
	}
	return &gateLedger{Ledger: l, store: st, dataClass: c.dataClass(), coldStart: c.Gate.ColdStart}
}

func (l *gateLedger) RecordOutcome(ctx context.Context, o contract.Outcome, cs *contract.Case) (port.PR, error) {
	o.DataClass = l.dataClass
	inc, err := l.store.GetIncident(ctx, o.Incident)
	if err != nil {
		return port.PR{}, err
	}
	if inc != nil && inc.Diagnosis != nil {
		switch inc.Diagnosis.GateTier {
		case contract.GateTierLabBypass:
			o.GateBypassed = true
		case contract.GateTierColdStart:
			if l.coldStart {
				if err := l.label(ctx, &o); err != nil {
					return port.PR{}, err
				}
			}
		}
	}
	return l.Ledger.RecordOutcome(ctx, o, cs)
}

// label: the cold-start outcome's label from the human's action on its PR, or the audit request.
func (l *gateLedger) label(ctx context.Context, o *contract.Outcome) error {
	human, source, ok := gate.MergeLabel(*o, RejectedAsWrong)
	if !ok {
		return nil
	}
	o.MergeVerdict = human
	if source == contract.LabelMerge {
		past, err := l.Outcomes(ctx, o.Category, "", 0)
		if err != nil {
			return err
		}
		n := 1
		for _, p := range past {
			if p.Incident != o.Incident && (p.LabelSource == contract.LabelMerge || p.LabelSource == contract.LabelAudit) {
				n++
			}
		}
		if gate.Audited(n) {
			o.LabelSource = contract.LabelAudit
			o.Note = joinReasonCN(o.Note, i18n.T("coldstart.audit", human))
			return nil // Human stays empty: not a sample until the human chooses
		}
	}
	o.Human, o.LabelSource = human, source
	o.Note = joinReasonCN(o.Note, i18n.T("coldstart.label", source))
	return nil
}

// RejectedAsWrong: a closing reason that says the diagnosis or the fix was wrong (any catalog language).
func RejectedAsWrong(reason string) bool {
	r := strings.ToLower(reason)
	for _, t := range append(i18n.All("coldstart.reject-diagnosis"), i18n.All("coldstart.reject-fix")...) {
		if t != "" && strings.Contains(r, strings.ToLower(t)) {
			return true
		}
	}
	return false
}

// accuracy: the accuracy gate over l as configured; with gate.cold_start it counts only outcomes of the instance's own
// data class that did not pass by the lab bypass, and voids a category's merge labels on audit disagreement.
func (c *Config) accuracy(l port.Ledger) *gate.Accuracy {
	g := c.accuracyGate()
	a := &gate.Accuracy{Ledger: l, ExcludeRolloutCures: c.Gate.ExcludeRolloutCures, Window: g.Window, MinSamples: g.MinSamples, Threshold: g.Threshold}
	if c.Gate.ColdStart {
		a.DataClass, a.AuditVoid = c.dataClass(), true
	}
	return a
}

// emptyLedger: a ledger with no outcomes (a replay's cold-start question: what a freshly installed instance decides).
type emptyLedger struct{}

func (emptyLedger) RecordOutcome(context.Context, contract.Outcome, *contract.Case) (port.PR, error) {
	return port.PR{}, nil
}
func (emptyLedger) Outcomes(context.Context, string, string, int) ([]contract.Outcome, error) {
	return nil, nil
}
