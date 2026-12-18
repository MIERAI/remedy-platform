// Package gate: the accuracy gate of design §5 (decided 2026-11-30).
//
// Per (category, layer) and diagnoser, over the most recent 30 labeled outcomes from the ledger: a
// PR is allowed only with ≥ 20 samples and accuracy ≥ 0.90; otherwise report-only, with a reason in
// Chinese. There is no stored "open" flag: the gate is recomputed on every call, so a category that
// falls below 90% goes back to report-only by itself (the reason then says it was downgraded).
//
// Accurate = Human == "correct" and, for outcomes that had a PR, State == resolved. Outcomes without
// a human label (Human "" or "unknown") are not samples yet. With ExcludeRolloutCures a resolution that rests on a
// rollout alone (Outcome.Cure rollout, no cause check) is not accurate either.
package gate

import (
	"context"
	"fmt"
	"slices"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Accuracy implements the Gate shape shared with internal/diagnose and internal/ai.
type Accuracy struct {
	Ledger     port.Ledger
	Window     int     // default 30
	MinSamples int     // default 20
	Threshold  float64 // default 0.90
	// Gated: diagnosers subject to the gate (default: only "ai"). Others are allowed (rules are
	// deterministic and covered by case tests instead).
	Gated map[string]bool
	// ExcludeRolloutCures (gate.exclude_rollout_cures): a resolved PR whose cure is a rollout with no check of the cause
	// (Outcome.Cure rollout, no VerifiedCause) is a sample but not accurate (AccurateStrict): the pods were replaced and
	// the symptom went, which does not show that the diagnosed cause was the one. Off = Accurate as before.
	ExcludeRolloutCures bool
	// DataClass (gate.cold_start, coldstart.go): only outcomes recorded by an instance of this data class
	// (Outcome.DataClass; one without a class is not counted: where it came from is unknown) and not passed by the lab bypass (Outcome.GateBypassed) are samples.
	// "" = every outcome, as before.
	DataClass string
	// AuditVoid (gate.cold_start): a category whose spot checks disagree with its merges more than 10% of the time
	// (MergeLabelsVoid) loses its merge labels (Outcome.LabelSource merge are not samples). Off = as before.
	AuditVoid bool
}

func (g *Accuracy) params() (int, int, float64) {
	w, m, t := g.Window, g.MinSamples, g.Threshold
	if w == 0 {
		w = 30
	}
	if m == 0 {
		m = 20
	}
	if t == 0 {
		t = 0.90
	}
	return w, m, t
}

// Stats: the numbers behind a decision.
type Stats struct {
	Samples  int
	Correct  int
	Accuracy float64
}

// Accurate reports whether one outcome counts as accurate, and whether it is a sample at all.
func Accurate(o contract.Outcome) (accurate, sample bool) {
	switch o.Human {
	case "correct":
		if o.PR != "" && o.State != contract.OutcomeResolved {
			return false, true // diagnosis confirmed, but the fix did not resolve it (or was rejected)
		}
		return true, true
	case "incorrect":
		return false, true
	}
	return false, false
}

// AccurateStrict: Accurate, except that a resolved PR cured by a rollout with no check of the cause (Outcome.Cure
// rollout and no VerifiedCause in Outcome.Verified) is not accurate (still a sample).
func AccurateStrict(o contract.Outcome) (accurate, sample bool) {
	acc, sample := Accurate(o)
	if acc && o.PR != "" && o.Cure == contract.CureRollout && !slices.Contains(o.Verified, contract.VerifiedCause) {
		return false, sample
	}
	return acc, sample
}

// Compute returns the stats over the most recent window samples of outcomes (most recent first),
// keeping only the given layer.
func Compute(outcomes []contract.Outcome, layer contract.Layer, window int) Stats {
	return compute(outcomes, layer, window, Accurate)
}

// ComputeStrict: Compute with AccurateStrict.
func ComputeStrict(outcomes []contract.Outcome, layer contract.Layer, window int) Stats {
	return compute(outcomes, layer, window, AccurateStrict)
}

func compute(outcomes []contract.Outcome, layer contract.Layer, window int, accurate func(contract.Outcome) (bool, bool)) Stats {
	var s Stats
	for _, o := range outcomes {
		if s.Samples >= window {
			break
		}
		if o.Layer != layer {
			continue
		}
		acc, sample := accurate(o)
		if !sample {
			continue
		}
		s.Samples++
		if acc {
			s.Correct++
		}
	}
	if s.Samples > 0 {
		s.Accuracy = float64(s.Correct) / float64(s.Samples)
	}
	return s
}

// compute: Compute or ComputeStrict as configured.
func (g *Accuracy) compute(outcomes []contract.Outcome, layer contract.Layer, window int) Stats {
	if g.ExcludeRolloutCures {
		return ComputeStrict(outcomes, layer, window)
	}
	return Compute(outcomes, layer, window)
}

// Allow: may a diagnosis of this category / layer by this diagnoser lead to a PR? Samples of every
// model count (see AllowModel).
func (g *Accuracy) Allow(ctx context.Context, category string, layer contract.Layer, by string) (bool, string, error) {
	return g.AllowModel(ctx, category, layer, by, "")
}

// AllowModel is Allow keyed by the model as well: with a model, only outcomes of diagnoses made by that
// model (Outcome.Model) are samples — an escalation model's record never opens the gate for the primary
// model, nor the other way round (design §5). Outcomes without a model (written before 2026-12-01) count
// only for model "".
func (g *Accuracy) AllowModel(ctx context.Context, category string, layer contract.Layer, by, model string) (bool, string, error) {
	v, why, err := g.VerdictModel(ctx, category, layer, by, model)
	return v == VerdictOpen || v == VerdictNotGated, why, err
}

// VerdictModel: AllowModel's answer with the kind of decision (coldstart.go): the same reason text.
func (g *Accuracy) VerdictModel(ctx context.Context, category string, layer contract.Layer, by, model string) (Verdict, string, error) {
	gated := g.Gated
	if gated == nil {
		gated = map[string]bool{"ai": true}
	}
	if !gated[by] {
		return VerdictNotGated, i18n.T("gate.not-gated", by), nil
	}
	if layer != contract.L0NoFix && layer != contract.L1Config && layer != contract.L2Spec {
		return VerdictLayer, i18n.T("gate.layer", layer), nil
	}
	w, minN, th := g.params()
	// Ask for more than the window: outcomes of other layers of the same category are skipped.
	all, err := g.Ledger.Outcomes(ctx, category, by, w*10)
	if err != nil {
		return "", "", fmt.Errorf("gate: ledger: %w", err)
	}
	voidMerge := g.AuditVoid && MergeLabelsVoid(all, category)
	var mine []contract.Outcome
	for _, o := range all {
		if o.Track == contract.TrackMitigation {
			continue // mitigations have their own key (AllowMitigation)
		}
		if !g.counts(o) || (voidMerge && o.LabelSource == contract.LabelMerge) {
			continue
		}
		if o.Category == category && (o.By == "" || o.By == by) && (model == "" || o.Model == model) {
			mine = append(mine, o)
		}
	}
	now := g.compute(mine, layer, w)
	key := i18n.T("gate.key", category, layer)
	if model != "" {
		key += i18n.T("gate.model", model)
	}
	if now.Samples >= minN && now.Accuracy >= th {
		return VerdictOpen, i18n.T("gate.open",
			key, now.Samples, now.Accuracy*100, now.Correct, now.Samples, th*100, minN), nil
	}
	// Was it open one outcome ago? Then this is an automatic downgrade.
	downgraded := false
	if len(mine) > 1 {
		prev := g.compute(mine[1:], layer, w)
		downgraded = prev.Samples >= minN && prev.Accuracy >= th
	}
	switch {
	case downgraded:
		return VerdictDowngraded, i18n.T("gate.downgraded",
			key, now.Accuracy*100, now.Correct, now.Samples, th*100), nil
	case now.Samples < minN:
		return VerdictFew, i18n.T("gate.few", key, now.Samples, minN), nil
	default:
		return VerdictLow, i18n.T("gate.low",
			key, now.Samples, now.Accuracy*100, now.Correct, now.Samples, th*100), nil
	}
}

// AccurateMitigation: one mitigation-track outcome as a sample. Accurate = the human says the
// mitigation was right and, when it had a PR, verification found it mitigated (rejected or
// not-effective mitigations count against it).
func AccurateMitigation(o contract.Outcome) (accurate, sample bool) {
	switch o.Human {
	case "correct":
		if o.PR != "" && o.State != contract.OutcomeMitigated {
			return false, true
		}
		return true, true
	case "incorrect":
		return false, true
	}
	return false, false
}

// AllowMitigation: may a mitigation of this op ("<plugin>/<op>", e.g. gitops/rollback) proposed by this
// diagnoser lead to a PR? Same window, sample minimum and threshold as Allow, over the mitigation-track
// outcomes of that op only (design §6.7) — a mitigation is judged on whether it restored service, not on
// whether the root diagnosis was right. Ungated diagnosers (rules) are allowed.
func (g *Accuracy) AllowMitigation(ctx context.Context, op string, by string) (bool, string, error) {
	return g.AllowMitigationModel(ctx, op, by, "")
}

// AllowMitigationModel is AllowMitigation keyed by the model as well (see AllowModel).
func (g *Accuracy) AllowMitigationModel(ctx context.Context, op, by, model string) (bool, string, error) {
	gated := g.Gated
	if gated == nil {
		gated = map[string]bool{"ai": true}
	}
	if !gated[by] {
		return true, i18n.T("gate.not-gated", by), nil
	}
	w, minN, th := g.params()
	all, err := g.Ledger.Outcomes(ctx, "", by, 0)
	if err != nil {
		return false, "", fmt.Errorf("gate: ledger: %w", err)
	}
	var s Stats
	for _, o := range all {
		if s.Samples >= w {
			break
		}
		if o.Track != contract.TrackMitigation || o.Op != op || (o.By != "" && o.By != by) || (model != "" && o.Model != model) || !g.counts(o) {
			continue
		}
		acc, sample := AccurateMitigation(o)
		if !sample {
			continue
		}
		s.Samples++
		if acc {
			s.Correct++
		}
	}
	if s.Samples > 0 {
		s.Accuracy = float64(s.Correct) / float64(s.Samples)
	}
	key := i18n.T("gate.mit-key", op)
	if model != "" {
		key += i18n.T("gate.model", model)
	}
	if s.Samples >= minN && s.Accuracy >= th {
		return true, i18n.T("gate.mit-open", key, s.Samples, s.Accuracy*100, s.Correct, s.Samples), nil
	}
	if s.Samples < minN {
		return false, i18n.T("gate.few", key, s.Samples, minN), nil
	}
	return false, i18n.T("gate.low", key, s.Samples, s.Accuracy*100, s.Correct, s.Samples, th*100), nil
}
