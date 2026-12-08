package server

import (
	"context"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Correlated alerts of one workload (design §6.18, v5 / evidence runs): an SLO fan-out often alerts the same workload
// several times (availability, latency and SLI-absent of web: one lock, three alerts), each its own incident and each a
// full model diagnosis of the same evidence — 3 incidents and 10-18 calls for one fault, with conclusions that
// sometimes disagree. Pure service-level incidents of the same namespace and workload that start within
// Cascade.Window of each other are one group: the earliest is the lead and is diagnosed alone; the others wait for it,
// then share its diagnosis (no model call, no cost, no fix of their own: they end report-only with a reference to the
// lead) and close when their own alert clears. Nothing crosses workloads (a caller and its dependency are different
// targets with their own evidence), and object-state symptoms (crash, not ready, ...) never take part: they are root
// candidates with evidence of their own. When the lead ends (resolved, rejected, not effective) while a sibling's alert
// still fires, the sibling is diagnosed on its own.

// AnnotationCorrelatedWith: on a sibling's symptom: the lead incident whose diagnosis it shares.
const AnnotationCorrelatedWith = "remedy.correlated_with"

// sourceCorrelated: the prefix of contract.Diagnosis.Source of a copied diagnosis.
const sourceCorrelated = "correlated:"

func correlatedSibling(inc port.Incident) bool {
	return inc.Diagnosis != nil && strings.HasPrefix(inc.Diagnosis.Source, sourceCorrelated)
}

// leadStates: states in which an incident's diagnosis stands (reported, being fixed or waiting to be fixed).
var leadStates = map[string]bool{StateDiagnosed: true, StateProposed: true, StatePROpen: true, StateMerged: true,
	StateVerifying: true, StateReportOnly: true, StateNoFix: true}

// correlate: for a pure service-level incident, whether it is a sibling of an earlier incident of the same workload.
// lead "" = not a sibling (diagnose it as usual); wait = the lead has no diagnosis yet (hold the sibling); otherwise
// the sibling was just closed as correlated with the lead.
func (s *Server) correlate(ctx context.Context, r *Report, v cascadeView, inc port.Incident, now time.Time) (lead string, wait bool) {
	c := s.o.Cascade
	sy := inc.Symptom
	if !c.Hold || !c.Correlate || !serviceKinds[sy.Kind] || len(inc.PreviousFixes) > 0 || len(inc.Tried) > 0 ||
		sy.Target.Namespace == "" || sy.Target.Name == "" || correlatedSibling(inc) || inc.Diagnosis != nil {
		return "", false
	}
	var best *port.Incident
	for i := range v.group {
		o := &v.group[i]
		if o.ID == inc.ID || !serviceKinds[o.Symptom.Kind] || o.Symptom.Target.Namespace != sy.Target.Namespace ||
			o.Symptom.Target.Name != sy.Target.Name || len(o.PreviousFixes) > 0 || len(o.Tried) > 0 || correlatedSibling(*o) {
			continue
		}
		if d := o.Symptom.StartsAt.Sub(sy.StartsAt); d > c.Window || d < -c.Window {
			continue
		}
		if !leadBefore(*o, inc) {
			continue
		}
		if best == nil || leadBefore(*o, *best) {
			best = o
		}
	}
	if best == nil {
		return "", false
	}
	if best.Diagnosis == nil || best.Diagnosis.Conclusion == nil || !leadStates[best.State] {
		if best.State == StateOpen || best.State == StateDiagnosing {
			if now.Sub(inc.CreatedAt) >= c.HoldTimeout {
				return "", false // the lead is slow: diagnose on its own
			}
			if sy.Annotations[AnnotationHeldBy] != best.ID {
				inc.Symptom.Annotations = withAnnotation(sy.Annotations, AnnotationHeldBy, best.ID)
				inc.UpdatedAt = now
				s.put(ctx, r, inc)
			}
			return best.ID, true
		}
		return "", false
	}
	d := *best.Diagnosis
	d.ID, d.Symptom, d.Source, d.Cost = inc.Symptom.ID+"/correlated/"+best.ID, inc.Symptom.ID, sourceCorrelated+best.ID, nil
	d.Fix, d.Mitigation, d.Verify, d.ReportOnly = nil, nil, nil, true
	d.Reason = joinReasonCN(d.Reason, i18n.T("srv.correlated", best.ID))
	inc.Diagnosis = &d
	inc.Symptom.Annotations = withAnnotation(sy.Annotations, AnnotationCorrelatedWith, best.ID)
	inc.State, inc.UpdatedAt = StateReportOnly, now
	o := outcome(inc, contract.OutcomeReportOnly, now, i18n.T("srv.correlated", best.ID))
	inc.Outcome = &o
	if s.put(ctx, r, inc) {
		r.Skipped = append(r.Skipped, inc.ID+": "+o.Note)
	}
	return best.ID, false
}

// leadBefore: a is ahead of b in a group: earlier onset, then id.
func leadBefore(a, b port.Incident) bool {
	if !a.Symptom.StartsAt.Equal(b.Symptom.StartsAt) {
		return a.Symptom.StartsAt.Before(b.Symptom.StartsAt)
	}
	return a.ID < b.ID
}

// releaseCorrelated: a sibling whose lead ended (resolved, rejected, not effective, or is gone) while its own alert
// still fires is diagnosed on its own: back to open, without the copied diagnosis.
func (s *Server) releaseCorrelated(ctx context.Context, r *Report, now time.Time, sc alertScan) {
	sibs, err := s.d.Store.ListByState(ctx, StateReportOnly)
	if err != nil {
		r.fail(err)
		return
	}
	for _, inc := range sibs {
		if !correlatedSibling(inc) || (sc.scanned(s) && !sc.active[inc.Symptom.Fingerprint]) {
			continue
		}
		lead, err := s.d.Store.GetIncident(ctx, inc.Symptom.Annotations[AnnotationCorrelatedWith])
		if err == nil && lead != nil && leadStates[lead.State] {
			continue
		}
		inc.Diagnosis, inc.Outcome, inc.State, inc.UpdatedAt = nil, nil, StateOpen, now
		inc.Symptom.Annotations = withAnnotation(inc.Symptom.Annotations, AnnotationCorrelatedWith, "")
		inc.Symptom.Annotations = withAnnotation(inc.Symptom.Annotations, AnnotationHeldBy, "")
		s.put(ctx, r, inc)
	}
}
