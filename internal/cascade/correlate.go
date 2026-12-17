package cascade

// Correlated alerts of one workload (design §6.18, v5 / evidence runs): an SLO fan-out often alerts the same workload
// several times (availability, latency and SLI-absent of web: one lock, three alerts), each its own incident and each a
// full model diagnosis of the same evidence — 3 incidents and 10-18 calls for one fault, with conclusions that
// sometimes disagree. Pure service-level incidents of the same namespace and workload that start within
// Cascade.Window of each other are one group: the earliest is the lead and is diagnosed alone; the others wait for it,
// then share its diagnosis (no model call, no cost, no fix of their own: they end report-only with a reference to the
// lead) and close when their own alert clears. Nothing crosses workloads (a caller and its dependency are different
// targets with their own evidence), and object-state symptoms (crash, not ready, ...) never take part: they are root
// candidates with evidence of their own. When the lead ends (resolved, rejected, not effective) while a sibling's alert
// still fires, the sibling is diagnosed on its own (Release).

import (
	"context"
	"time"

	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// AnnotationCorrelatedWith: on a sibling's symptom: the lead incident whose diagnosis it shares.
const AnnotationCorrelatedWith = "remedy.correlated_with"

// leadStates: states in which an incident's diagnosis stands (reported, being fixed or waiting to be fixed).
var leadStates = map[string]bool{admission.StateDiagnosed: true, admission.StateProposed: true, admission.StatePROpen: true,
	admission.StateMerged: true, admission.StateVerifying: true, admission.StateReportOnly: true, admission.StateNoFix: true}

// correlate: for a pure service-level incident that is a sibling of an earlier incident of the same workload, its
// decision: held while the lead has no diagnosis, else closed with the lead's diagnosis. ok false = not a sibling (or
// the lead is slow / gone): decide as usual.
func (p *Policy) correlate(v view, inc port.Incident, now time.Time) (admission.Decision, bool) {
	c := p.Cascade
	sy := inc.Symptom
	if !c.Hold || !c.Correlate || !serviceKinds[sy.Kind] || len(inc.PreviousFixes) > 0 || len(inc.Tried) > 0 ||
		sy.Target.Namespace == "" || sy.Target.Name == "" || admission.Correlated(inc) || inc.Diagnosis != nil {
		return admission.Decision{}, false
	}
	var best *port.Incident
	for i := range v.group {
		o := &v.group[i]
		if o.ID == inc.ID || !serviceKinds[o.Symptom.Kind] || o.Symptom.Target.Namespace != sy.Target.Namespace ||
			o.Symptom.Target.Name != sy.Target.Name || len(o.PreviousFixes) > 0 || len(o.Tried) > 0 || admission.Correlated(*o) {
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
		return admission.Decision{}, false
	}
	if best.Diagnosis == nil || best.Diagnosis.Conclusion == nil || !leadStates[best.State] {
		if best.State != admission.StateOpen && best.State != admission.StateDiagnosing || now.Sub(inc.CreatedAt) >= c.HoldTimeout {
			return admission.Decision{}, false // the lead ended without a diagnosis, or is slow: diagnose on its own
		}
		d := admission.Decision{Incident: inc, Action: admission.Hold, By: best.ID}
		if sy.Annotations[admission.AnnotationHeldBy] != best.ID {
			d.Incident.Symptom.Annotations = withAnnotation(sy.Annotations, admission.AnnotationHeldBy, best.ID)
			d.Incident.UpdatedAt, d.Changed = now, true
		}
		return d, true
	}
	d := *best.Diagnosis
	d.ID, d.Symptom, d.Source, d.Cost = inc.Symptom.ID+"/correlated/"+best.ID, inc.Symptom.ID, admission.SourceCorrelated+best.ID, nil
	d.Fix, d.Mitigation, d.Verify, d.ReportOnly = nil, nil, nil, true
	d.Shadow = nil // counted once, on the lead incident
	d.Reason = joinReason(d.Reason, i18n.T("srv.correlated", best.ID))
	inc.Diagnosis = &d
	inc.Symptom.Annotations = withAnnotation(sy.Annotations, AnnotationCorrelatedWith, best.ID)
	inc.State, inc.UpdatedAt = admission.StateReportOnly, now
	return admission.Decision{Incident: inc, Action: admission.Close, Outcome: contract.OutcomeReportOnly,
		Note: i18n.T("srv.correlated", best.ID)}, true
}

// leadBefore: a is ahead of b in a group: earlier onset, then id.
func leadBefore(a, b port.Incident) bool {
	if !a.Symptom.StartsAt.Equal(b.Symptom.StartsAt) {
		return a.Symptom.StartsAt.Before(b.Symptom.StartsAt)
	}
	return a.ID < b.ID
}

// Release implements admission.Policy: a sibling whose lead ended (resolved, rejected, not effective, or is gone)
// while its own alert still fires is diagnosed on its own: back to open, without the copied diagnosis.
func (p *Policy) Release(ctx context.Context, st admission.Reader, in admission.Input) ([]port.Incident, error) {
	sibs, err := st.ListByState(ctx, admission.StateReportOnly)
	if err != nil {
		return nil, err
	}
	var out []port.Incident
	for _, inc := range sibs {
		if !admission.Correlated(inc) || (in.Scan.Complete && !in.Scan.Active[inc.Symptom.Fingerprint]) {
			continue
		}
		if inc.Symptom.Annotations[AnnotationReflapOf] != "" {
			continue // a re-flap (reflap.go): its previous incident ended on purpose; closed when its alert clears
		}
		lead, err := st.GetIncident(ctx, inc.Symptom.Annotations[AnnotationCorrelatedWith])
		if err == nil && lead != nil && leadStates[lead.State] {
			continue
		}
		inc.Diagnosis, inc.Outcome, inc.State, inc.UpdatedAt = nil, nil, admission.StateOpen, in.Now
		inc.Symptom.Annotations = withAnnotation(inc.Symptom.Annotations, AnnotationCorrelatedWith, "")
		inc.Symptom.Annotations = withAnnotation(inc.Symptom.Annotations, admission.AnnotationHeldBy, "")
		out = append(out, inc)
	}
	return out, nil
}

func joinReason(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}
