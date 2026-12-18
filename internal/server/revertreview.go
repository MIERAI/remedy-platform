package server

// The revert review (verify.revert_review, design §6.41; default off, registered unverified): the regression watch's
// revert of a fix is reviewed a settle period after the revert went live (verifycheck.ReviewRevert). The verdict is
// recorded in the ledger (contract 1.8: revert-wrong / revert-confirmed under <incident>.review), and a wrong revert
// gives the fix back to the incident: the incident is reopened for diagnosis (when it ended report-only or
// not-effective and nothing else holds its symptom) and the fix leaves its tried list, so it may be proposed again —
// once per incident (a second wrong revert of the same fix is recorded only).
//
// The review's inputs ride on the revert incident's symptom annotations (written by openRevert when the switch is
// on), and the time the revert went live is noted while the revert incident is being verified: nothing in the kernel
// keeps them.
//
// A revert that never went live (its incident ended report-only, rejected or no-fix — e.g. the action policy allows
// no mitigation, or a human closed the revert PR) left the fix in place: the review then looks at the fix from the
// regression watch's decision (verifycheck: Kept). A wrong verdict there gives the fix back to the tried list only —
// the fix is still live, so the incident is not reopened.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
	"github.com/MIERAI/remedy-platform/internal/verify"
	"github.com/MIERAI/remedy-platform/internal/verifycheck"
)

// Annotations of a revert incident (the regression watch's own incident) the review reads and writes.
const (
	AnnotationRevertAlerts  = "remedy.revert_alerts"  // the new alert identities, comma-separated
	AnnotationRevertTrigger = "remedy.revert_trigger" // the reverted incident's triggering-alert query ("" = none)
	AnnotationRevertSource  = "remedy.revert_source"  // the source both are asked
	AnnotationRevertOutcome = "remedy.revert_outcome" // the regressed outcome (JSON): what the review's record copies
	AnnotationRevertLive    = "remedy.revert_live"    // when the revert went live (RFC 3339)
	AnnotationRevertKept    = "remedy.revert_kept"    // the revert never went live: when the regression was decided (RFC 3339)
	AnnotationRevertReview  = "remedy.revert_review"  // the verdict (revert-wrong | revert-confirmed | inconclusive)
)

// ReviewInconclusive: the review's queries kept failing for two more settle periods after it was due.
const ReviewInconclusive = "inconclusive"

// DefaultRevertSettle: the settle period when the config does not set one.
const DefaultRevertSettle = 10 * time.Minute

// RevertReview: the review's parameters (Deps.RevertReview; nil = off).
type RevertReview struct {
	Settle time.Duration
}

func (rv *RevertReview) settle() time.Duration {
	if rv.Settle > 0 {
		return rv.Settle
	}
	return DefaultRevertSettle
}

// ReviewPending: inc is a revert incident (of the review: switch on) whose review has not decided yet and will — its
// revert went live, or its incident ended without the revert going live (the fix stayed: reviewed from the
// regression) — so the zoo's runner waits for it. Read from the incident itself, not only from what a pass already
// noted: a runner polling between the revert incident's end and the next pass must already wait.
func ReviewPending(inc port.Incident) bool {
	a := inc.Symptom.Annotations
	if inc.Symptom.Source != SourceRegressionWatch || a[AnnotationRevertAlerts] == "" || a[AnnotationRevertReview] != "" {
		return false
	}
	return a[AnnotationRevertLive] != "" || a[AnnotationRevertKept] != "" || inc.LiveAt != nil || revertKept(inc)
}

// revertKept: the revert incident ended without its revert going live.
func revertKept(inc port.Incident) bool {
	return inc.LiveAt == nil && (inc.State == StateReportOnly || inc.State == StateRejected || inc.State == StateNoFix)
}

// reviewAnnotations: what openRevert writes on the revert incident when the review is on.
func (s *Server) reviewAnnotations(from port.Incident, d verify.Decision) map[string]string {
	if s.d.RevertReview == nil || d.Outcome == nil || d.Regression == nil {
		return nil
	}
	b, err := json.Marshal(d.Outcome)
	if err != nil {
		return nil
	}
	return map[string]string{
		AnnotationRevertAlerts:  strings.Join(d.Regression.New, ","),
		AnnotationRevertTrigger: verify.TriggerQuery(from.Symptom),
		AnnotationRevertSource:  from.Proposal.Verify.Source,
		AnnotationRevertOutcome: string(b),
	}
}

// reviewReverts: one pass of the review over the revert incidents.
func (s *Server) reviewReverts(ctx context.Context, r *Report, now time.Time) {
	if s.d.RevertReview == nil || s.d.Verifier == nil {
		return
	}
	incs, err := s.d.Store.ListByState(ctx, allStates...)
	if err != nil {
		r.fail(fmt.Errorf("revert review: store: %w", err))
		return
	}
	for _, inc := range incs {
		a := inc.Symptom.Annotations
		if inc.Symptom.Source != SourceRegressionWatch || a[AnnotationRevertAlerts] == "" || a[AnnotationRevertReview] != "" {
			continue
		}
		if a[AnnotationRevertLive] == "" && a[AnnotationRevertKept] == "" {
			switch {
			case inc.LiveAt != nil: // the revert is live and being verified: note when it went live
				s.annotate(ctx, r, inc, AnnotationRevertLive, inc.LiveAt.UTC().Format(time.RFC3339))
			case revertKept(inc): // ended, never live: the fix stayed; reviewed from the regression's decision
				s.annotate(ctx, r, inc, AnnotationRevertKept, inc.Symptom.StartsAt.UTC().Format(time.RFC3339))
			}
			continue
		}
		s.reviewOne(ctx, r, inc, now)
	}
}

func (s *Server) annotate(ctx context.Context, r *Report, inc port.Incident, k, v string) bool {
	inc.Symptom.Annotations = maps.Clone(inc.Symptom.Annotations)
	inc.Symptom.Annotations[k] = v
	return s.put(ctx, r, inc)
}

// reviewOne: the review of one revert incident whose revert went live (or ended never live), once it is due.
func (s *Server) reviewOne(ctx context.Context, r *Report, rev port.Incident, now time.Time) {
	a := rev.Symptom.Annotations
	kept := a[AnnotationRevertLive] == ""
	base := a[AnnotationRevertLive]
	if kept {
		base = a[AnnotationRevertKept]
	}
	live, err := time.Parse(time.RFC3339, base)
	if err != nil {
		s.annotate(ctx, r, rev, AnnotationRevertReview, ReviewInconclusive)
		return
	}
	settle := s.d.RevertReview.settle()
	in := verifycheck.ReviewInput{Namespace: rev.Symptom.Target.Namespace, New: strings.Split(a[AnnotationRevertAlerts], ","),
		Trigger: a[AnnotationRevertTrigger], LiveAt: live, Settle: settle, Kept: kept}
	if now.Before(in.Due()) {
		return
	}
	var res verifycheck.ReviewResult
	src, ok := s.d.Verifier.Sources.Get(a[AnnotationRevertSource])
	if !ok {
		err = fmt.Errorf("unknown source %q", a[AnnotationRevertSource])
	} else {
		res, err = verifycheck.ReviewRevert(ctx, src, in, now)
	}
	if err != nil {
		r.fail(fmt.Errorf("revert review %s: %w", rev.ID, err))
		if now.After(in.Due().Add(2 * settle)) {
			s.annotate(ctx, r, rev, AnnotationRevertReview, ReviewInconclusive)
			s.d.Log.Warn("revert review: inconclusive", "incident", rev.ID, "err", err)
		}
		return
	}
	if !s.annotate(ctx, r, rev, AnnotationRevertReview, res.Verdict) {
		return
	}
	var o contract.Outcome
	if err := json.Unmarshal([]byte(a[AnnotationRevertOutcome]), &o); err != nil || o.Incident == "" {
		r.fail(fmt.Errorf("revert review %s: the regressed outcome: %v", rev.ID, err))
		return
	}
	note := reviewNote(res, settle, kept)
	reopened := ""
	if res.Verdict == contract.OutcomeRevertWrong {
		reopened = s.giveBack(ctx, r, o, now, kept)
		note += "; " + reopened
	}
	ro := contract.Outcome{Schema: contract.SchemaOutcome, Incident: o.Incident, Proposal: o.Proposal, Category: o.Category,
		Layer: o.Layer, By: o.By, Entry: o.Entry, Model: o.Model, State: res.Verdict, PR: o.PR, MergedAt: o.MergedAt, Note: note,
		Track: o.Track, Op: o.Op, DataClass: o.DataClass, At: now}
	s.record(ctx, r, ro)
	s.d.Log.Warn("revert review", "incident", o.Incident, "proposal", o.Proposal, "verdict", res.Verdict,
		"persisted", res.Persisted, "symptom_returned", res.Returned, "revert_live", !kept, "given_back", reopened)
}

func reviewNote(res verifycheck.ReviewResult, settle time.Duration, kept bool) string {
	switch {
	case kept && res.Cleared:
		return i18n.T("rr.kept-cleared", settle)
	case kept:
		return i18n.T("rr.kept-persisted", settle, strings.Join(res.Persisted, ", "))
	case res.Returned:
		return i18n.T("rr.returned", settle)
	case len(res.Persisted) > 0:
		return i18n.T("rr.persisted", settle, strings.Join(res.Persisted, ", "))
	}
	return i18n.T("rr.confirmed", settle)
}

// giveBack: a wrong revert gives the fix back to its incident (see the file comment); kept (the fix is still live):
// the tried list only, never reopened. Returns what was done, as a note.
func (s *Server) giveBack(ctx context.Context, r *Report, o contract.Outcome, now time.Time, kept bool) string {
	inc, err := s.d.Store.GetIncident(ctx, o.Incident)
	if err != nil || inc == nil {
		return i18n.T("rr.gone")
	}
	got, again := WithFixBack(*inc, o.Proposal)
	if !again {
		return i18n.T("rr.once")
	}
	note := i18n.T("rr.allowed")
	if kept {
		note = i18n.T("rr.kept-allowed")
	} else if got.State == StateReportOnly || got.State == StateNotEffective {
		other, err := s.d.Store.FindOpenByFingerprint(ctx, got.Symptom.Fingerprint)
		switch {
		case err != nil:
			r.fail(fmt.Errorf("revert review %s: %w", got.ID, err))
		case other != nil && other.ID != got.ID:
			note = i18n.T("rr.other", other.ID)
		default:
			got.State, got.Diagnosis, got.Proposal, got.PR, got.LiveAt = StateDiagnosing, nil, nil, nil, nil
			note = i18n.T("rr.reopened")
		}
	}
	got.UpdatedAt = now
	if !s.put(ctx, r, got) {
		return i18n.T("rr.gone")
	}
	return note
}

// WithFixBack: inc with the fix of proposal (any round) out of its previous fixes and its tried entry marked
// revert-wrong, so the fix may be proposed again. again = false: a revert of the same fix was already found wrong
// once on this incident — inc is returned unchanged (no loop of fix, revert, fix).
func WithFixBack(inc port.Incident, proposal string) (port.Incident, bool) {
	for _, t := range inc.Tried {
		if t.Outcome == contract.OutcomeRevertWrong && propose.SameProposal(t.Proposal, proposal) {
			return inc, false
		}
	}
	tried := make([]contract.PreviousFix, len(inc.Tried))
	copy(tried, inc.Tried)
	for i := len(tried) - 1; i >= 0; i-- {
		if tried[i].Outcome == contract.OutcomeRegressed && propose.SameProposal(tried[i].Proposal, proposal) {
			tried[i].Outcome = contract.OutcomeRevertWrong
			break
		}
	}
	var prev []string
	for _, p := range inc.PreviousFixes {
		if !propose.SameProposal(p, proposal) {
			prev = append(prev, p)
		}
	}
	inc.Tried, inc.PreviousFixes = tried, prev
	return inc, true
}
