package server

import (
	"context"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
)

// The loop's side of a pass's concurrency and of one change per object (design §6.18): up to Workers diagnoses at the
// same time (context + diagnoser); everything after the diagnosis (ledger, reports, fixtures) is serialized, and
// proposals stay one at a time with a per-target lock.

func objKey(ns, name string) string { return ns + "/" + name }

func (s *Server) workers() int {
	if s.o.Workers < 1 {
		return 1
	}
	return s.o.Workers
}

func (r *Report) merge(p Report) {
	r.Opened = append(r.Opened, p.Opened...)
	r.PRs = append(r.PRs, p.PRs...)
	r.Reports = append(r.Reports, p.Reports...)
	r.Outcomes = append(r.Outcomes, p.Outcomes...)
	r.Errors = append(r.Errors, p.Errors...)
	r.Skipped = append(r.Skipped, p.Skipped...)
	r.Fixtures = append(r.Fixtures, p.Fixtures...)
	r.Scans = append(r.Scans, p.Scans...)
	r.Gaps = append(r.Gaps, p.Gaps...)
	r.Held = append(r.Held, p.Held...)
	for k, v := range p.Incidents {
		if r.Incidents == nil {
			r.Incidents = map[string]string{}
		}
		r.Incidents[k] = v
	}
}

// targetLocks: one change in flight per object. An incident whose change would edit an object that another
// incident's open PR, merged or verifying change edits waits (stays diagnosed / proposed) until that one ends —
// two fixes on one workload at the same time make neither verifiable.
type targetLocks map[string]string // ns/name → incident

func inFlight(inc port.Incident) bool {
	switch inc.State {
	case StatePROpen, StateMerged, StateVerifying:
		return inc.Proposal != nil
	}
	return false
}

func (s *Server) targetLocks(ctx context.Context) (targetLocks, error) {
	incs, err := s.d.Store.ListByState(ctx, StatePROpen, StateMerged, StateVerifying)
	if err != nil {
		return nil, err
	}
	l := targetLocks{}
	for _, inc := range incs {
		l.add(inc)
	}
	return l, nil
}

func (l targetLocks) add(inc port.Incident) {
	if inFlight(inc) {
		t := inc.Proposal.Target
		l[objKey(t.Namespace, propose.TargetName(t))] = inc.ID
	}
}

// busy: the incident holding a lock on an object this incident's pending change(s) would edit ("" = free).
func (l targetLocks) busy(inc port.Incident) string {
	d := inc.Diagnosis
	if d == nil {
		return ""
	}
	var changes []contract.FixSpec
	if d.Fix != nil {
		changes = append(changes, *d.Fix)
	}
	if d.Mitigation != nil {
		changes = append(changes, d.Mitigation.Fix)
	}
	for _, c := range changes {
		t := propose.ChangedTarget(inc.Symptom, c)
		if other := l[objKey(t.Namespace, propose.TargetName(t))]; other != "" && other != inc.ID {
			return other
		}
	}
	return ""
}

// bindToRoot: a held incident released after its root was fixed (resolved) whose diagnosis leads to the very
// proposal the root already applied is not applied again: it ends bound to the root's outcome (same fix, same
// verified result). Only the root track; no ledger record (the root's outcome is already the experience).
func (s *Server) bindToRoot(ctx context.Context, r *Report, inc *port.Incident, now time.Time) bool {
	id := inc.Symptom.Annotations[AnnotationHeldBy]
	if id == "" || inc.Diagnosis == nil || inc.ID == id {
		return false
	}
	root, err := s.d.Store.GetIncident(ctx, id)
	if err != nil || root == nil || root.State != StateResolved || root.Outcome == nil || root.Proposal == nil || root.Proposal.Track != "" {
		return false
	}
	p, err := propose.Build(inc.ID, inc.Symptom, *inc.Diagnosis, inc.PreviousFixes, now)
	if err != nil || !propose.SameProposal(p.ID, root.Proposal.ID) {
		return false
	}
	o := *root.Outcome
	o.Incident, o.At, o.Note = inc.ID, now, i18n.T("srv.bound-to-root", root.ID, p.ID)
	inc.Proposal, inc.Outcome, inc.State, inc.UpdatedAt = root.Proposal, &o, StateResolved, now
	if s.put(ctx, r, *inc) {
		r.Skipped = append(r.Skipped, inc.ID+": "+o.Note)
	}
	return true
}
