package cascade

// Re-flap merge (A5 intake design v0.1 §2.1, step 4; switch intake.merge, default off): an alert that clears and fires
// again opens a new incident each time (one fingerprint is one incident only while it is open), and each new incident
// is a new diagnosis — a model run on the same evidence. When the alert fires again within Reflap of the end of its
// previous incident, and that incident had a diagnosis but no fix, the new incident borrows the diagnosis: no model
// call, no fix of its own, report only, closed when its alert clears (like a correlated sibling: the source is
// "correlated:<previous incident>"). A previous incident that a fix ended (a PR, a tried fix, an outcome other than
// no-fix / report-only) is never borrowed from: that is a recurrence, diagnosed again and counted by the repeat-fix
// limit. Nor is a parked one (a dead letter).

import (
	"context"
	"time"

	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// AnnotationReflapOf: on a re-flap's symptom: the previous incident of its fingerprint whose diagnosis it borrows.
const AnnotationReflapOf = "remedy.reflap_of"

// reflaps: the latest ended incident per fingerprint that a re-fire may borrow from (nil when off or nothing to admit).
// Reads the resolved incidents once per round (the store's read interface has no lookup by fingerprint; A5 design
// §5 item 4: not changed in the first version).
func (p *Policy) reflaps(ctx context.Context, st admission.Reader, todo []port.Incident, now time.Time) (map[string]port.Incident, error) {
	if p.Reflap <= 0 || len(todo) == 0 {
		return nil, nil
	}
	ended, err := st.ListByState(ctx, admission.StateResolved)
	if err != nil {
		return nil, err
	}
	out := map[string]port.Incident{}
	for _, inc := range ended {
		if now.Sub(inc.UpdatedAt) > p.Reflap || !borrowable(inc) {
			continue
		}
		if o, ok := out[inc.Symptom.Fingerprint]; !ok || inc.UpdatedAt.After(o.UpdatedAt) {
			out[inc.Symptom.Fingerprint] = inc
		}
	}
	return out, nil
}

// borrowable: an ended incident with a diagnosis and no fix.
func borrowable(inc port.Incident) bool {
	d := inc.Diagnosis
	if d == nil || d.Conclusion == nil || inc.PR != nil || len(inc.PreviousFixes) > 0 || len(inc.Tried) > 0 || admission.DeadLettered(inc) {
		return false
	}
	return inc.Outcome == nil || inc.Outcome.State == contract.OutcomeNoFix || inc.Outcome.State == contract.OutcomeReportOnly
}

// reflap: inc's decision when it is a re-fire of an ended incident it may borrow from; ok false = decide as usual.
func (p *Policy) reflap(prev map[string]port.Incident, inc port.Incident, now time.Time) (admission.Decision, bool) {
	if prev == nil || inc.Diagnosis != nil || len(inc.PreviousFixes) > 0 || len(inc.Tried) > 0 {
		return admission.Decision{}, false
	}
	o, ok := prev[inc.Symptom.Fingerprint]
	if since := inc.CreatedAt.Sub(o.UpdatedAt); !ok || o.ID == inc.ID || since < 0 || since > p.Reflap {
		return admission.Decision{}, false
	}
	d := *o.Diagnosis
	d.ID, d.Symptom, d.Source, d.Cost = inc.Symptom.ID+"/reflap/"+o.ID, inc.Symptom.ID, admission.SourceCorrelated+o.ID, nil
	d.Fix, d.Mitigation, d.Verify, d.ReportOnly, d.Shadow = nil, nil, nil, true, nil
	note := i18n.T("srv.reflap", o.ID, p.Reflap)
	d.Reason = joinReason(d.Reason, note)
	inc.Diagnosis = &d
	inc.Symptom.Annotations = withAnnotation(inc.Symptom.Annotations, AnnotationReflapOf, o.ID)
	inc.State, inc.UpdatedAt = admission.StateReportOnly, now
	return admission.Decision{Incident: inc, Action: admission.Close, Outcome: contract.OutcomeReportOnly, Note: note}, true
}
