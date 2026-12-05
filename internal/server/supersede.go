package server

import (
	"context"
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

// Object-state fixes outrank symptom fixes (design §6.8). On one object, a fix that undoes what happened to it
// (rollback, restore-probe, restore-config, restore-scheduling, resync, revert) is worth more than one that works around the symptom (more
// memory / CPU / replicas, new probe timings). When such a diagnosis arrives with at least the confidence of an
// in-flight symptom fix on the same object, the symptom fix is withdrawn: still a PR → a comment says why and the
// incident ends rejected-by-platform; merged / verifying → it ends not-effective (superseded), so its incident is
// diagnosed again later. The object's lock is then free for the object-state fix. Seen in ITBench TEST: a rollback
// waited behind a wrong resource fix.
var objectStateOps = map[string]bool{"rollback": true, "restore-probe": true, "restore-config": true, "restore-scheduling": true, "resync": true, "revert": true}
var symptomOps = map[string]bool{"set-resources": true, "set-replicas": true, "scale-out": true, "set-probe": true}

func confidence(d *contract.Diagnosis) float64 {
	if d == nil || d.Conclusion == nil {
		return 0
	}
	return d.Conclusion.Confidence
}

// supersede: true when the in-flight fix of other was withdrawn for inc's object-state fix.
func (s *Server) supersede(ctx context.Context, r *Report, inc port.Incident, other string, locks targetLocks, now time.Time) bool {
	d := inc.Diagnosis
	if d == nil || d.Fix == nil || !objectStateOps[d.Fix.Op] {
		return false
	}
	o, err := s.d.Store.GetIncident(ctx, other)
	if err != nil || o == nil || o.Proposal == nil || !symptomOps[o.Proposal.Change.Op] {
		return false
	}
	if confidence(d) < confidence(o.Diagnosis) {
		return false
	}
	note := i18n.T("srv.superseded", inc.ID, d.Fix.Op, o.Proposal.Change.Op)
	switch o.State {
	case StatePROpen:
		if o.PR != nil && s.d.Forge != nil {
			if err := s.d.Forge.Comment(ctx, o.PR.Repo, o.PR.ID, note); err != nil {
				r.fail(fmt.Errorf("comment %s: %w", o.ID, err))
			}
		}
		o.State = StateRejected
		out := outcome(*o, contract.OutcomeRejected, now, note)
		o.Outcome = &out
	case StateMerged, StateVerifying:
		out := outcome(*o, contract.OutcomeNotEffective, now, note)
		*o = verify.Reopen(*o, &out, now) // diagnosed again later (with the withdrawn fix remembered)
		o.Outcome = &out
	default:
		return false
	}
	o.UpdatedAt = now
	if !s.put(ctx, r, *o) {
		return false
	}
	s.record(ctx, r, *o.Outcome)
	for k, v := range locks {
		if v == o.ID {
			delete(locks, k)
		}
	}
	r.Skipped = append(r.Skipped, o.ID+": "+note)
	return true
}
