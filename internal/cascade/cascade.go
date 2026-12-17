// Package cascade: the default admission policy of the intake extension point (admission.Policy; design §6.18,
// architecture v2 §4 "进口", step A5). It reads the store, never writes it: the loop applies its decisions.
//
// Cascades: one fault in a namespace makes its callers alert too — an SLO burn per caller, each its own incident.
// Diagnosed in arrival order, the root incident waits behind its downstream ones, and each downstream diagnosis is a
// model run that can only find "the dependency is failing". None of the following drops an incident:
//
//   - order: likely roots first — a symptom about the state of an object (crash loop, not ready, rollout / replicas,
//     failed job, target down) before a pure service-level symptom (SLO burn, SLI absent); a known dependency (an
//     earlier diagnosis put the cause in it) before its callers; earlier onset before later.
//   - hold: while a root candidate of the same namespace and time window is open (being diagnosed or fixed, not
//     yet resolved or mitigated), a pure service-level incident waits — at most HoldTimeout from its creation. When
//     its alert clears meanwhile it is closed as resolved by that root without a diagnosis; otherwise it is diagnosed
//     normally once the root is no longer open or the timeout passed.
//   - correlate (correlate.go): one workload's service-level alerts share the first one's diagnosis.
//   - settle: an alert of a complete scanner is diagnosed only once it has fired Settle long; one that cleared before
//     anyone looked is closed without a diagnosis.
//   - re-flap (reflap.go; default off): an alert that fires again soon after its incident ended without a fix borrows
//     that incident's diagnosis.
//   - storm (storm.go; default off): under an alert storm new incidents are collected before the root-first order and
//     diagnoses are capped per round.
package cascade

import (
	"context"
	"sort"
	"time"

	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Options: cascade (remedy.yaml cascade:).
type Options struct {
	Hold        bool
	Window      time.Duration // root and held incident start within this of each other (default 15m)
	HoldTimeout time.Duration // a held incident is diagnosed after this long anyway (default 10m)
	// Correlate: pure service-level incidents of one workload that start within Window of each other share the first one's
	// diagnosis (correlate.go). Default on with Hold.
	Correlate bool
}

// Policy: the admission policy. Zero value: root-first order only, no hold, no correlation, no settling.
type Policy struct {
	Cascade Options
	// Settle: alerts (complete scanners) are diagnosed only after firing this long.
	Settle time.Duration
	// ReportOnly: the loop's mode (a reported incident whose alert still fires is an open root).
	ReportOnly bool
	// Reflap: a re-fire within this of its previous incident's end borrows that incident's diagnosis (reflap.go;
	// intake.merge; 0 = off).
	Reflap time.Duration
	// Storm: batching under an alert storm (storm.go; intake.storm; nil = off). Keeps state between rounds: the loop
	// must use one Policy for its life when set.
	Storm *Storm
}

var _ admission.Policy = (*Policy)(nil)

// stateKinds: symptoms about the state of an object — the likely root of a cascade.
var stateKinds = map[string]bool{
	intake.KindCrashLoop: true, intake.KindPodNotReady: true, intake.KindRolloutStuck: true, intake.KindJobFailed: true,
	intake.KindTargetDown: true, intake.KindVolumeFilling: true, intake.KindCPUThrottling: true, intake.KindNode: true,
}

// serviceKinds: pure service-level symptoms — what a cascade adds downstream; only these are ever held.
var serviceKinds = map[string]bool{
	intake.KindLatencyBurn: true, intake.KindAvailabilityBurn: true, intake.KindProbeFailure: true,
	intake.KindFreshnessBurn: true, intake.KindSLIAbsent: true, intake.KindTrafficDrop: true, intake.KindConsumerLag: true,
}

// Admit implements admission.Policy.
func (p *Policy) Admit(ctx context.Context, st admission.Reader, in admission.Input) ([]admission.Decision, error) {
	v, err := p.view(ctx, st)
	if err != nil {
		return nil, err
	}
	todo := append([]port.Incident(nil), in.Todo...)
	v.order(todo) // likely roots first
	prev, err := p.reflaps(ctx, st, todo, in.Now)
	if err != nil {
		return nil, err
	}
	out := make([]admission.Decision, 0, len(todo))
	for _, inc := range todo {
		if admission.FromCompleteScanner(inc.Symptom) && len(inc.PreviousFixes) == 0 && len(inc.Tried) == 0 {
			if in.Scan.Complete && !in.Scan.Active[inc.Symptom.Fingerprint] {
				// cleared before anyone looked: nothing to diagnose (a diagnosis of a past state can not be
				// re-checked against the present anyway) — a held incident: its root's fix cleared it
				inc.State, inc.UpdatedAt = admission.StateResolved, in.Now
				out = append(out, admission.Decision{Incident: inc, Action: admission.Close, Note: resolvedNote(inc)})
				continue
			}
			if p.Settle > 0 && in.Now.Sub(inc.Symptom.StartsAt) < p.Settle {
				out = append(out, admission.Decision{Incident: inc, Action: admission.Wait}) // not settled yet
				continue
			}
		}
		if d, ok := p.reflap(prev, inc, in.Now); ok {
			out = append(out, d)
			continue
		}
		if d, ok := p.correlate(v, inc, in.Now); ok {
			out = append(out, d)
			continue
		}
		if root := p.holder(v, inc, in.Now); root != "" {
			d := admission.Decision{Incident: inc, Action: admission.Hold, By: root}
			if inc.Symptom.Annotations[admission.AnnotationHeldBy] != root {
				d.Incident.Symptom.Annotations = withAnnotation(inc.Symptom.Annotations, admission.AnnotationHeldBy, root)
				d.Incident.UpdatedAt, d.Changed = in.Now, true
			}
			out = append(out, d)
			continue
		}
		out = append(out, admission.Decision{Incident: inc, Action: admission.Diagnose})
	}
	if p.Storm != nil { // the store's incidents too: a fresh process (`remedy once`) sees the wave already opened
		out = p.Storm.apply(append(append([]port.Incident(nil), in.Todo...), v.group...), out, in.Now)
	}
	return out, nil
}

// rootCandidate: an incident whose symptom is an object's state, or whose diagnosis put the cause in another object
// (a dependency, a drifted object).
func rootCandidate(inc port.Incident) bool {
	if stateKinds[inc.Symptom.Kind] {
		return true
	}
	d := inc.Diagnosis
	return d != nil && d.Conclusion != nil && (d.Target != nil || d.Conclusion.Category == "config_drift")
}

func rootClass(inc port.Incident) int {
	switch {
	case rootCandidate(inc):
		return 0
	case serviceKinds[inc.Symptom.Kind]:
		return 2
	}
	return 1
}

func objKey(ns, name string) string { return ns + "/" + name }

// view: the incidents that matter for ordering and holding, read once per round.
type view struct {
	holders []port.Incident // open root candidates
	deps    map[string]bool // ns/name of objects an earlier diagnosis put the cause in
	group   []port.Incident // every incident that can lead or be correlated (open, or with a standing diagnosis; correlate.go)
}

// openRootStates: a root candidate in one of these is still being diagnosed or fixed.
func (p *Policy) openRootStates() []string {
	st := []string{admission.StateOpen, admission.StateDiagnosing, admission.StateDiagnosed, admission.StateProposed,
		admission.StatePROpen, admission.StateMerged, admission.StateVerifying, admission.StateNoFix}
	if p.ReportOnly {
		st = append(st, admission.StateReportOnly) // reported, alert still firing (closed when it clears)
	}
	return st
}

func (p *Policy) view(ctx context.Context, st admission.Reader) (view, error) {
	v := view{deps: map[string]bool{}}
	incs, err := st.ListByState(ctx, p.openRootStates()...)
	if err != nil {
		return v, err
	}
	all, err := st.ListByState(ctx, append(p.openRootStates(), admission.StateReportOnly)...)
	if err != nil {
		return v, err
	}
	for _, inc := range all {
		if inc.State == admission.StateOpen || inc.State == admission.StateDiagnosing || leadStates[inc.State] {
			v.group = append(v.group, inc)
		}
	}
	for _, inc := range incs {
		if d := inc.Diagnosis; d != nil && d.Target != nil && d.Target.Name != "" {
			ns := d.Target.Namespace
			if ns == "" {
				ns = inc.Symptom.Target.Namespace
			}
			v.deps[objKey(ns, d.Target.Name)] = true
		}
		// a root that was fixed or mitigated once (Tried) holds nothing any more: what still fires is re-checked
		if rootCandidate(inc) && inc.Symptom.Target.Namespace != "" && len(inc.Tried) == 0 && len(inc.PreviousFixes) == 0 {
			v.holders = append(v.holders, inc)
		}
	}
	return v, nil
}

// order: likely roots first (see the package comment). Stable for equal keys.
func (v view) order(todo []port.Incident) {
	dep := func(inc port.Incident) int {
		if v.deps[objKey(inc.Symptom.Target.Namespace, inc.Symptom.Target.Name)] {
			return 0
		}
		return 1
	}
	sort.SliceStable(todo, func(i, j int) bool {
		a, b := todo[i], todo[j]
		if ca, cb := rootClass(a), rootClass(b); ca != cb {
			return ca < cb
		}
		if da, db := dep(a), dep(b); da != db {
			return da < db
		}
		if !a.Symptom.StartsAt.Equal(b.Symptom.StartsAt) {
			return a.Symptom.StartsAt.Before(b.Symptom.StartsAt)
		}
		return a.ID < b.ID
	})
}

// holder: the open root candidate a pure service-level incident waits for ("" = diagnose it now).
func (p *Policy) holder(v view, inc port.Incident, now time.Time) string {
	c := p.Cascade
	if !c.Hold || !serviceKinds[inc.Symptom.Kind] || len(inc.PreviousFixes) > 0 || len(inc.Tried) > 0 {
		return ""
	}
	ns := inc.Symptom.Target.Namespace
	if ns == "" || now.Sub(inc.CreatedAt) >= c.HoldTimeout {
		return ""
	}
	best := ""
	for _, h := range v.holders {
		if h.ID == inc.ID || h.Symptom.Target.Namespace != ns {
			continue
		}
		if d := h.Symptom.StartsAt.Sub(inc.Symptom.StartsAt); d > c.Window || d < -c.Window {
			continue
		}
		if best == "" || h.ID < best {
			best = h.ID
		}
	}
	return best
}

// resolvedNote: why an incident whose alert cleared before its diagnosis is closed.
func resolvedNote(inc port.Incident) string {
	if root := inc.Symptom.Annotations[admission.AnnotationHeldBy]; root != "" {
		return i18n.T("srv.resolved-by-root", root)
	}
	return i18n.T("srv.resolved-before")
}

// withAnnotation: a copy of m with k = v (symptom maps are shared with the stored incident).
func withAnnotation(m map[string]string, k, v string) map[string]string {
	out := make(map[string]string, len(m)+1)
	for key, val := range m {
		out[key] = val
	}
	out[k] = v
	return out
}
