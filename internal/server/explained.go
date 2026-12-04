package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Explained by the root (design §6.18): a held incident whose root reached a conclusion WITHOUT a fix the platform
// can land (report-only, manual, L0) would otherwise wait out the hold timeout and then be diagnosed on its own,
// without the root's context. Instead it is linked to the root right away: a platform diagnosis "explained by root
// <id>, pending the root's manual fix" with the root's category and target, no model call, state no-fix (it ends
// when its alert clears). It is opened again — and diagnosed normally — when the root closes (or was fixed /
// mitigated once) while its own alert still fires — or, still firing ExplainedTimeout (default 30m) after it opened,
// with the root as context: an independent fault in the same namespace is not hidden for ever.
const (
	AnnotationExplainedBy = "remedy.explained_by"
	// AnnotationCascadeRoot: the open root's conclusion, for an incident diagnosed after its hold timed out (AI
	// document cascade_root).
	AnnotationCascadeRoot = "remedy.cascade_root"
)

// ByCascade: Diagnosis.By of an explained incident.
const ByCascade = "cascade"

// concludedWithoutFix: the root has a conclusion and the platform will land nothing for it (report-only — in
// report-only mode every diagnosis ends so — or no-fix).
func concludedWithoutFix(h port.Incident) bool {
	d := h.Diagnosis
	return d != nil && d.Conclusion != nil && (h.State == StateReportOnly || h.State == StateNoFix)
}

func rootTarget(h port.Incident) *contract.Target {
	if h.Diagnosis != nil && h.Diagnosis.Target != nil {
		t := *h.Diagnosis.Target
		return &t
	}
	t := h.Symptom.Target
	return &t
}

// explain links a held incident to its concluded root.
func (s *Server) explain(ctx context.Context, r *Report, inc port.Incident, h port.Incident, now time.Time) {
	c := h.Diagnosis.Conclusion
	t := rootTarget(h)
	cause := i18n.T("srv.explained-by-root", h.ID, t.Namespace+"/"+t.Name, c.Category, c.Cause)
	d := contract.Diagnosis{Schema: contract.SchemaDiagnosis, Symptom: inc.Symptom.ID, By: ByCascade, Target: t, At: now,
		Hypotheses: []contract.Hypothesis{{Statement: cause, Accepted: true}},
		Conclusion: &contract.Conclusion{Category: c.Category, Layer: c.Layer, Cause: cause, Confidence: c.Confidence},
		Reason:     i18n.T("srv.explained-reason", h.ID)}
	inc.Diagnosis, inc.State, inc.UpdatedAt = &d, StateNoFix, now
	inc.Symptom.Annotations = withAnnotation(inc.Symptom.Annotations, AnnotationExplainedBy, h.ID)
	if !s.put(ctx, r, inc) {
		return
	}
	r.Skipped = append(r.Skipped, inc.ID+": "+cause)
	if s.o.ReportOnly && s.d.Reporter != nil {
		s.sink.Lock()
		if p, err := s.d.Reporter.Report(ctx, inc); err != nil {
			r.fail(fmt.Errorf("report %s: %w", inc.ID, err))
		} else {
			r.Reports = append(r.Reports, p)
		}
		s.sink.Unlock()
	}
}

// reopenExplained: explained incidents whose root closed (or was fixed / mitigated once) while their own alert still
// fires are opened again for a diagnosis of their own.
func (s *Server) reopenExplained(ctx context.Context, r *Report, now time.Time, sc alertScan) error {
	incs, err := s.d.Store.ListByState(ctx, StateNoFix)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	for _, inc := range incs {
		root := inc.Symptom.Annotations[AnnotationExplainedBy]
		if root == "" || (fromCompleteScanner(inc.Symptom) && (!sc.scanned(s) || !sc.active[inc.Symptom.Fingerprint])) {
			continue // not explained, or its alert is gone (it ends no-fix as usual)
		}
		h, err := s.d.Store.GetIncident(ctx, root)
		if err != nil {
			return fmt.Errorf("store: %w", err)
		}
		open := h != nil && (h.State == StateReportOnly || h.State == StateNoFix) && len(h.Tried) == 0 && s.rootOpen(*h, sc)
		if open && now.Sub(inc.CreatedAt) < s.explainedTimeout() {
			continue // the root is still open without a fix: still explained
		}
		if open { // a wrong guess must not hide an independent fault for ever: diagnosed with the root as context
			inc.Symptom.Annotations = withAnnotation(inc.Symptom.Annotations, AnnotationCascadeRoot, rootContext(*h))
		}
		ann := make(map[string]string, len(inc.Symptom.Annotations))
		for k, v := range inc.Symptom.Annotations {
			if k != AnnotationExplainedBy {
				ann[k] = v
			}
		}
		inc.Symptom.Annotations = ann
		inc.Diagnosis, inc.State, inc.UpdatedAt = nil, StateOpen, now
		s.put(ctx, r, inc)
	}
	return nil
}

func (s *Server) explainedTimeout() time.Duration {
	if t := s.o.Cascade.ExplainedTimeout; t > 0 {
		return t
	}
	return defaultExplainedTimeout
}

// rootContext: the open root as text for an incident diagnosed while it is still open.
func rootContext(h port.Incident) string {
	t := rootTarget(h)
	var b strings.Builder
	fmt.Fprintf(&b, "An open incident %s in the same namespace started around the same time (%s on %s/%s, alert start %s) and is "+
		"the likely root of this one.", h.ID, h.Symptom.Kind, t.Namespace, t.Name, h.Symptom.StartsAt.UTC().Format(time.RFC3339))
	if d := h.Diagnosis; d != nil && d.Conclusion != nil {
		fmt.Fprintf(&b, " Its diagnosis: %s (%s): %s", d.Conclusion.Category, d.Conclusion.Layer, d.Conclusion.Cause)
	} else {
		b.WriteString(" It has no conclusion yet.")
	}
	b.WriteString(" Check whether this symptom is its effect (calls to it, a readiness check on it) before blaming this target.")
	return b.String()
}
