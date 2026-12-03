package server

import (
	"context"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// concurrentChanges (verify.Verifier.Concurrent): other incidents whose change went live (merged) in the same
// namespace between from and to — the regression watch does not attribute new alerts to one fix when several went live.
func (s *Server) concurrentChanges(ctx context.Context, inc port.Incident, from, to time.Time) ([]string, error) {
	incs, err := s.d.Store.ListByState(ctx, StateMerged, StateVerifying, StateResolved, StateDiagnosing, StateDiagnosed, StateProposed, StatePROpen, StateNoFix, StateReportOnly)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, o := range incs {
		if o.ID == inc.ID || o.Symptom.Target.Namespace != inc.Symptom.Target.Namespace {
			continue
		}
		at := o.LiveAt
		if at == nil && o.PR != nil {
			at = o.PR.MergedAt
		}
		if at != nil && !at.Before(from) && !at.After(to) {
			out = append(out, o.ID)
		}
	}
	return out, nil
}
