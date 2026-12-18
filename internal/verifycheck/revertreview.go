package verifycheck

// The revert review (verify.revert_review, design §6.41; default off): the regression watch's revert is not final.
// A settle period after the revert of a fix went live, the platform looks again at what the watch saw:
//
//   - the new alerts the watch named still fire (or fire again) after the settle period → the revert did not end them,
//     so the fix was not their cause: the revert was wrong;
//   - the incident's own triggering alert fires after the settle period (it came back, or never went with the fix
//     gone) → the fix was working: the revert was wrong. Read over the same window as the new alerts: until
//     2026-12-18 it was read from the moment the revert went live, so an original alert still clearing then (a
//     database still recovering from the right fix, ~40 s after the revert) counted as "came back" and biased the
//     review toward "wrong";
//   - neither → the regression went with the revert: confirmed.
//
// When the revert never went live (its incident ended report-only / rejected / no-fix: e.g. an action policy allows no
// mitigation), the fix stayed live and the review looks at the fix instead (Kept, from the regression watch's
// decision): the new alerts all stopped with the fix still in place → the regression was not the fix's (it passed
// on its own): wrong; any still firing after the settle period → confirmed (the same window: from the decision plus
// one settle period). The triggering alert is not read then
// (with the fix in place it says whether the fix works, not whether the regression was the fix's).
//
// Only the platform's own signals are read (ALERTS of the namespace, the triggering alert); nothing about the fault
// or the scenario.

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// ReviewInput: what the review looks at.
type ReviewInput struct {
	Namespace string
	New       []string  // the alert identities the regression watch named (alertKey)
	Trigger   string    // verify.TriggerQuery of the reverted incident's symptom ("" = not alert-born: not checked)
	LiveAt    time.Time // the revert went live (Kept: the regression watch decided)
	Settle    time.Duration
	Kept      bool // the revert never went live: the fix stayed (see the file comment)
}

// Due: when the review may decide — the revert live for two settle periods (the first lets the alerts clear, the
// second is watched).
func (in ReviewInput) Due() time.Time { return in.LiveAt.Add(2 * in.Settle) }

// ReviewResult: the review's verdict.
type ReviewResult struct {
	Verdict   string   // contract.OutcomeRevertWrong | contract.OutcomeRevertConfirmed
	Persisted []string // the new alerts that fired after the settle period
	Returned  bool     // the triggering alert fired again after the revert went live
	Cleared   bool     // Kept: every new alert stopped with the fix in place
}

// ReviewRevert decides the review at now (≥ in.Due()). An error leaves it undecided (asked again next pass).
func ReviewRevert(ctx context.Context, src port.Source, in ReviewInput, now time.Time) (ReviewResult, error) {
	vs, ok := src.(vectorSource)
	if !ok {
		return ReviewResult{}, fmt.Errorf("revert review: source %s cannot list alerts", src.Name())
	}
	var r ReviewResult
	from := in.LiveAt.Add(in.Settle)
	asked := false
	if w := now.Sub(from); w >= time.Second && in.Namespace != "" && len(in.New) > 0 {
		asked = true
		q := fmt.Sprintf(`max_over_time(ALERTS{alertstate="firing",namespace=%q,alertname!~"Watchdog|InfoInhibitor",severity!="none"}[%ds])`,
			in.Namespace, int(w.Seconds()))
		seen, err := firing(ctx, vs, q, now)
		if err != nil {
			return ReviewResult{}, err
		}
		for _, k := range in.New {
			if hasKey(seen, k) {
				r.Persisted = append(r.Persisted, k)
			}
		}
		sort.Strings(r.Persisted)
	}
	if in.Kept {
		r.Cleared = asked && len(r.Persisted) == 0
		r.Verdict = contract.OutcomeRevertConfirmed
		if r.Cleared {
			r.Verdict = contract.OutcomeRevertWrong
		}
		return r, nil
	}
	if w := now.Sub(from); in.Trigger != "" && w >= time.Second {
		q := fmt.Sprintf("max_over_time((%s)[%ds:30s])", in.Trigger, int(w.Seconds()))
		res, err := src.Query(ctx, port.Query{Source: src.Name(), Expr: q, At: now, Name: "revert-review-trigger"})
		if err != nil {
			return ReviewResult{}, err
		}
		r.Returned = res.Value != nil && *res.Value > 0
	}
	r.Verdict = contract.OutcomeRevertConfirmed
	if r.Returned || len(r.Persisted) > 0 {
		r.Verdict = contract.OutcomeRevertWrong
	}
	return r, nil
}
