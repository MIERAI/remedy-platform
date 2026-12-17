package gate

// Per-op precision (design §5「按操作的精度」): of the changes of one op type (gitops/set-resources ...) that went
// live, how many did what they were for — resolved (root fix) / mitigated (mitigation) as opposed to not-effective,
// with the post-action check against the triggering signal (verify) deciding which. When an op's precision drops
// below the threshold over enough samples, that op is demoted to report-only for every diagnoser (rules
// included): the op itself is not doing its job here. Independent of the per-category accuracy gate and not
// bypassed by gate.lab_bypass.

import (
	"context"
	"fmt"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// OpPrecision: see the file comment. Zero values = defaults.
type OpPrecision struct {
	Ledger     port.Ledger
	Window     int     // most recent landed changes of the op considered; default 20
	MinSamples int     // below it the op is never demoted; default 5
	Threshold  float64 // demote below this precision; default 0.5
}

// OpStats: landed changes of one op.
type OpStats struct {
	Samples, Effective int
	Precision          float64
}

func (g *OpPrecision) params() (int, int, float64) {
	w, m, t := g.Window, g.MinSamples, g.Threshold
	if w == 0 {
		w = 20
	}
	if m == 0 {
		m = 5
	}
	if t == 0 {
		t = 0.5
	}
	return w, m, t
}

// OpSample: whether an outcome is a landed change of its op, and whether it was effective.
func OpSample(o contract.Outcome) (effective, sample bool) {
	if o.Op == "" || o.PR == "" {
		return false, false
	}
	switch o.State {
	case contract.OutcomeResolved:
		return true, true
	case contract.OutcomeMitigated:
		return o.Track == contract.TrackMitigation, true // a root fix that only mitigated did not fix
	case contract.OutcomeNotEffective, contract.OutcomeRegressed:
		return false, true // regressed: it went live and made things worse
	}
	return false, false // rejected, report-only, no-fix: never went live
}

// Stats over outcomes (most recent first) of op on track. A regressed outcome whose revert a revert review found
// wrong (contract.WrongReverts, verify.revert_review) is no sample: the regression was not the change's doing.
func (g *OpPrecision) Stats(outcomes []contract.Outcome, op, track string) OpStats {
	w, _, _ := g.params()
	wrong := contract.WrongReverts(outcomes)
	var s OpStats
	for _, o := range outcomes {
		if s.Samples >= w {
			break
		}
		if o.Op != op || o.Track != track || (o.State == contract.OutcomeRegressed && wrong[o.ReviewKey()]) {
			continue
		}
		eff, ok := OpSample(o)
		if !ok {
			continue
		}
		s.Samples++
		if eff {
			s.Effective++
		}
	}
	if s.Samples > 0 {
		s.Precision = float64(s.Effective) / float64(s.Samples)
	}
	return s
}

// AllowOp: may a change of op ("<plugin>/<op>") on track ("" root, mitigation) become a PR?
func (g *OpPrecision) AllowOp(ctx context.Context, op, track string) (bool, string, error) {
	if g == nil || g.Ledger == nil {
		return true, "", nil
	}
	w, minN, th := g.params()
	all, err := g.Ledger.Outcomes(ctx, "", "", w*20)
	if err != nil {
		return false, "", fmt.Errorf("op gate: ledger: %w", err)
	}
	s := g.Stats(all, op, track)
	what := op
	if track == contract.TrackMitigation {
		what += i18n.T("op.mit")
	}
	if s.Samples >= minN && s.Precision < th {
		return false, i18n.T("op.low",
			what, s.Samples, s.Effective, s.Precision*100, th*100), nil
	}
	return true, i18n.T("op.ok", what, s.Samples, s.Effective), nil
}
