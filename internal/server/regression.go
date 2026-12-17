package server

import (
	"context"
	"fmt"
	"strconv"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/gitops"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/verify"
	"github.com/MIERAI/remedy-platform/internal/verifycheck"
)

// SourceRegressionWatch: incidents the regression watch opens (a revert of a fix that made the namespace worse).
const SourceRegressionWatch = "regression-watch"

// openRevert (design §6.3「合并后的回退检测」): the fix of from went live and the namespace got worse. The platform
// proposes undoing it as its own incident, diagnosed by the platform (rule regression-watch: the facts are the
// verifier's own queries) with the revert as a mitigation — so it goes through every gate a mitigation does: one
// PR, dedupe by proposal id, rejection memory, rate limit, the per-op precision gate, never merged by the
// platform. The original incident is re-diagnosed meanwhile (verify reopened it with the regression in Tried).
func (s *Server) openRevert(ctx context.Context, r *Report, from port.Incident, d verify.Decision) {
	p := from.Proposal
	if p == nil || p.Change.Plugin != "gitops" || d.Regression == nil {
		return
	}
	sy := contract.Symptom{Schema: contract.SchemaSymptom, ID: "revert-" + from.ID, Fingerprint: SourceRegressionWatch + "/" + p.ID,
		Kind: "custom", Source: SourceRegressionWatch, StartsAt: d.Outcome.At, Target: from.Symptom.Target,
		Summary:     i18n.T("rw.summary", p.ID, from.ID),
		Labels:      map[string]string{"remedy_revert_of": p.ID, "remedy_revert_incident": from.ID, "namespace": from.Symptom.Target.Namespace},
		Annotations: s.reviewAnnotations(from, d)} // revertreview.go: nil when off
	if ex, err := s.d.Store.FindOpenByFingerprint(ctx, sy.Fingerprint); err != nil || ex != nil {
		if err != nil {
			r.fail(fmt.Errorf("revert %s: %w", from.ID, err))
		}
		return
	}
	ns := from.Symptom.Target.Namespace
	q := verifycheck.RevertVerifyQuery(ns)
	n := float64(len(d.Regression.New))
	ev := contract.Evidence{Name: "new_alerts", Source: from.Proposal.Verify.Source, Query: q, Value: &n, Text: fmt.Sprint(d.Regression.New), At: d.Outcome.At}
	why := i18n.T("rw.why", p.ID, d.Regression.New, d.Regression.Before)
	diag := contract.Diagnosis{Schema: contract.SchemaDiagnosis, ID: "diag-" + sy.ID, Symptom: sy.ID, By: "rule", Rule: "regression-watch",
		Hypotheses: []contract.Hypothesis{{Statement: why, Claims: []contract.Claim{{Evidence: ev, Rechecked: true, Holds: true}}, Accepted: true}},
		Conclusion: &contract.Conclusion{Category: "bad_deployment", Layer: contract.L3Code, Cause: why},
		Mitigation: &contract.Mitigation{Why: why,
			Fix: contract.FixSpec{Plugin: "gitops", Op: gitops.OpRevert, Fields: map[string]any{gitops.RevertField: p.ID}},
			Verify: &contract.VerifySpec{Source: from.Proposal.Verify.Source, Query: q, Expect: "<= " + strconv.Itoa(d.Regression.Before),
				Within: "2h", Hold: "15m", Mitigation: true}},
		Reason: i18n.T("rw.reason"), At: d.Outcome.At}
	inc := port.Incident{ID: incidentID(sy), Symptom: sy, State: StateDiagnosed, Diagnosis: &diag, CreatedAt: d.Outcome.At, UpdatedAt: d.Outcome.At}
	if s.put(ctx, r, inc) {
		r.Opened = append(r.Opened, inc.ID)
		s.d.Log.Warn("regression watch: revert proposed", "incident", from.ID, "proposal", p.ID, "new_alerts", d.Regression.New)
	}
}
