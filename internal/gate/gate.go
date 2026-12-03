// Package gate: the accuracy gate of design §5 (decided 2026-11-30).
//
// Per (category, layer) and diagnoser, over the most recent 30 labeled outcomes from the ledger: a
// PR is allowed only with ≥ 20 samples and accuracy ≥ 0.90; otherwise report-only, with a reason in
// Chinese. There is no stored "open" flag: the gate is recomputed on every call, so a category that
// falls below 90% goes back to report-only by itself (the reason then says it was downgraded).
//
// Accurate = Human == "correct" and, for outcomes that had a PR, State == resolved. Outcomes without
// a human label (Human "" or "unknown") are not samples yet.
package gate

import (
	"context"
	"fmt"

	"github.com/MIERAI/remedy-platform/internal/contract"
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

// Compute returns the stats over the most recent window samples of outcomes (most recent first),
// keeping only the given layer.
func Compute(outcomes []contract.Outcome, layer contract.Layer, window int) Stats {
	var s Stats
	for _, o := range outcomes {
		if s.Samples >= window {
			break
		}
		if o.Layer != layer {
			continue
		}
		acc, sample := Accurate(o)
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
	gated := g.Gated
	if gated == nil {
		gated = map[string]bool{"ai": true}
	}
	if !gated[by] {
		return true, fmt.Sprintf("%s 诊断不受准确率门控", by), nil
	}
	if layer != contract.L0NoFix && layer != contract.L1Config && layer != contract.L2Spec {
		return false, fmt.Sprintf("修复层 %s 只出报告（只有 L0/L1/L2 允许 AI 直接开 PR）", layer), nil
	}
	w, minN, th := g.params()
	// Ask for more than the window: outcomes of other layers of the same category are skipped.
	all, err := g.Ledger.Outcomes(ctx, category, by, w*10)
	if err != nil {
		return false, "", fmt.Errorf("gate: ledger: %w", err)
	}
	var mine []contract.Outcome
	for _, o := range all {
		if o.Track == contract.TrackMitigation {
			continue // mitigations have their own key (AllowMitigation)
		}
		if o.Category == category && (o.By == "" || o.By == by) && (model == "" || o.Model == model) {
			mine = append(mine, o)
		}
	}
	now := Compute(mine, layer, w)
	key := fmt.Sprintf("类别 %s / %s", category, layer)
	if model != "" {
		key += "（模型 " + model + "）"
	}
	if now.Samples >= minN && now.Accuracy >= th {
		return true, fmt.Sprintf("%s：最近 %d 个样本准确率 %.0f%%（%d/%d），达到门槛（≥%.0f%%，样本 ≥%d）",
			key, now.Samples, now.Accuracy*100, now.Correct, now.Samples, th*100, minN), nil
	}
	// Was it open one outcome ago? Then this is an automatic downgrade.
	downgraded := false
	if len(mine) > 1 {
		prev := Compute(mine[1:], layer, w)
		downgraded = prev.Samples >= minN && prev.Accuracy >= th
	}
	switch {
	case downgraded:
		return false, fmt.Sprintf("%s：准确率跌到 %.0f%%（%d/%d），低于 %.0f%%，已自动退回只出报告，请检查最近的误诊",
			key, now.Accuracy*100, now.Correct, now.Samples, th*100), nil
	case now.Samples < minN:
		return false, fmt.Sprintf("%s：已标注样本 %d 个，不足 %d 个，只出报告", key, now.Samples, minN), nil
	default:
		return false, fmt.Sprintf("%s：最近 %d 个样本准确率 %.0f%%（%d/%d），低于 %.0f%%，只出报告",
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
		return true, fmt.Sprintf("%s 诊断不受准确率门控", by), nil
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
		if o.Track != contract.TrackMitigation || o.Op != op || (o.By != "" && o.By != by) || (model != "" && o.Model != model) {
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
	key := "止血 " + op
	if model != "" {
		key += "（模型 " + model + "）"
	}
	if s.Samples >= minN && s.Accuracy >= th {
		return true, fmt.Sprintf("%s：最近 %d 个样本准确率 %.0f%%（%d/%d），达到门槛", key, s.Samples, s.Accuracy*100, s.Correct, s.Samples), nil
	}
	if s.Samples < minN {
		return false, fmt.Sprintf("%s：已标注样本 %d 个，不足 %d 个，只出报告", key, s.Samples, minN), nil
	}
	return false, fmt.Sprintf("%s：最近 %d 个样本准确率 %.0f%%（%d/%d），低于 %.0f%%，只出报告", key, s.Samples, s.Accuracy*100, s.Correct, s.Samples, th*100), nil
}
