package gate

// The accuracy gate's cold start (gate.cold_start, design §5 "冷启动", decided 2026-12-17). The gate's math does not
// change; this file gives the platform's cold-start tier what it needs from the gate:
//
//   - the kind of a decision (Verdict): the cold-start tier opens a low-trust draft PR only when the gate said "too
//     few samples" — never when it said "accuracy too low" or "downgraded";
//   - which outcomes count (Accuracy.DataClass): only outcomes of the instance's own data class that did not pass by
//     the lab bypass;
//   - the merge labels' spot check (MergeLabelsVoid): a cold-start PR a human merged is labeled by the platform
//     (Outcome.LabelSource merge); every fifth one is left for the human to label instead (audit), and a category
//     whose audits disagree with the merge more than 10% of the time loses its merge labels.

import "github.com/MIERAI/remedy-platform/internal/contract"

// Verdict: the kind of an accuracy-gate decision.
type Verdict string

// Verdicts.
const (
	VerdictNotGated   Verdict = "not-gated"  // the diagnoser is not gated (rules): allowed
	VerdictLayer      Verdict = "layer"      // L3 and above: report-only whatever the record
	VerdictOpen       Verdict = "open"       // enough samples, accurate enough: allowed
	VerdictFew        Verdict = "few"        // too few samples: report-only (the cold start's only case)
	VerdictLow        Verdict = "low"        // enough samples, not accurate enough: report-only
	VerdictDowngraded Verdict = "downgraded" // was open one outcome ago, fell below: report-only
)

// AuditDisagreement: the share of audited outcomes whose human answer differs from the merge above which a category's
// merge labels are void.
const AuditDisagreement = 0.10

// AuditEvery: one in this many merge labels is audited (left for the human to choose).
const AuditEvery = 5

// counts: whether o can be a sample at all under the configured data class (DataClass "" = every outcome).
func (g *Accuracy) counts(o contract.Outcome) bool {
	if g.DataClass == "" {
		return true
	}
	return !o.GateBypassed && o.DataClass == g.DataClass
}

// MergeLabelsVoid: the category's audited outcomes (LabelSource audit, a human label correct / incorrect, a merge
// verdict) disagree with the merge more than AuditDisagreement of the time.
func MergeLabelsVoid(outcomes []contract.Outcome, category string) bool {
	audited, differ := 0, 0
	for _, o := range outcomes {
		if o.Category != category || o.LabelSource != contract.LabelAudit || o.MergeVerdict == "" {
			continue
		}
		if o.Human != "correct" && o.Human != "incorrect" {
			continue // not answered yet
		}
		audited++
		if o.Human != o.MergeVerdict {
			differ++
		}
	}
	return audited > 0 && float64(differ)/float64(audited) > AuditDisagreement
}

// MergeLabel: the label a cold-start outcome gets from what the human did with its PR (design §5 "冷启动" 3), before
// the spot check. ok false = not a sample (a rejection without a reason that says the diagnosis or the fix was wrong;
// a resolution with no verified cause; a mitigation; no PR). reasonWrong reports whether a closing reason says the
// diagnosis or the fix was wrong.
func MergeLabel(o contract.Outcome, reasonWrong func(string) bool) (human, source string, ok bool) {
	if o.PR == "" || o.Track == contract.TrackMitigation {
		return "", "", false
	}
	switch o.State {
	case contract.OutcomeResolved:
		if o.MergedAt != nil && hasCause(o) {
			return "correct", contract.LabelMerge, true
		}
	case contract.OutcomeNotEffective, contract.OutcomeRegressed:
		if o.MergedAt != nil {
			return "incorrect", contract.LabelMerge, true
		}
	case contract.OutcomeRejected:
		if reasonWrong != nil && reasonWrong(o.Note) {
			return "incorrect", contract.LabelReject, true
		}
	}
	return "", "", false
}

func hasCause(o contract.Outcome) bool {
	for _, v := range o.Verified {
		if v == contract.VerifiedCause {
			return true
		}
	}
	return false
}

// Audited: whether the n-th merge label of a category (1-based, counting this one) is a spot check.
func Audited(n int) bool { return n > 0 && n%AuditEvery == 0 }
