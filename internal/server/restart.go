package server

// Restart limits and the escalation ladder in the loop (architecture v2 §3 item 4, §5; closed-loop plan §10; design
// §6.31). Both off by default (byte for byte as before):
//   - repeat-fix limit (Options.Repeat, decide.RepeatLimit): the same action on the same object proposed (a PR opened)
//     Limit times within Window, across incidents, is not proposed again: the diagnosis escalates one rung (its
//     mitigation, else report only for a human) and says how often it was tried;
//   - restart intensity (supervise.Intensity): a plugin call that faulted Limit times within Window backs off (in
//     internal/supervise); an incident whose steps did is handed to a human instead of being retried every pass.
// Every escalation is written to the incident's trace (event escalation) and counted (/metrics).

import (
	"context"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/policy"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
	"github.com/MIERAI/remedy-platform/internal/supervise"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

// Escalation kinds.
const (
	EscalateRepeat     = "repeat"      // repeat-fix limit
	EscalateStorm      = "storm"       // storm bound: PRs of one namespace, any action and object
	EscalateIntensity  = "intensity"   // restart intensity of an incident's steps
	EscalateDeadLetter = "dead_letter" // an incident's steps failed too often (Deps.DeadLetters)
)

// DeadLetterPolicy: counts an incident's failed steps (Deps.DeadLetters; nil = off). Given the stored incident and the
// failure: the incident to write (nil = nothing) and, at its bound, the note it is parked with ("" = not parked; the
// written incident then carries admission.AnnotationDeadLetter) and how often it failed.
type DeadLetterPolicy interface {
	Failed(inc port.Incident, err error, now time.Time) (write *port.Incident, park string, n int)
}

var allStates = []string{StateOpen, StateDiagnosing, StateDiagnosed, StateProposed, StatePROpen, StateMerged, StateVerifying,
	StateResolved, StateNotEffective, StateRejected, StateReportOnly, StateNoFix}

// check: the kernel's safety gate (policy.Gate.Check: the op table, the allow-list, the repeat-fix limit) over the
// diagnosis d of inc, right before anything of it may be proposed — after the diagnosis, after a revision, when a
// deferred proposal is proposed again. The repeat limit's and the storm bound's history is every incident's opened PR;
// what they stop is said in the reasons, traced and counted.
func (s *Server) check(ctx context.Context, r *Report, inc port.Incident, d *contract.Diagnosis, now time.Time) {
	g := policy.Gate{Allow: s.o.Allow, Repeat: s.o.Repeat, Ops: s.o.Ops}
	var hist []port.Incident
	loaded := false
	load := func() {
		if !loaded {
			var err error
			if hist, err = s.d.Store.ListByState(ctx, allStates...); err != nil {
				r.fail(fmt.Errorf("store: %w", err)) // no history: nothing is stopped
			}
			loaded = true
		}
	}
	tried := func(f contract.FixSpec, window time.Duration) int {
		load()
		t := propose.ChangedTarget(inc.Symptom, f)
		obj, action := objKey(t.Namespace, propose.TargetName(t)), f.Plugin+"/"+f.Op
		n := 0
		for _, o := range hist {
			p := o.Proposal
			if p == nil || o.PR == nil || p.Change.Plugin+"/"+p.Change.Op != action ||
				objKey(p.Target.Namespace, propose.TargetName(p.Target)) != obj || p.At.Before(now.Add(-window)) || p.At.After(now) {
				continue
			}
			n++
		}
		return n
	}
	opened := func(window time.Duration) int { // the storm bound: every opened PR of the namespace
		load()
		n := 0
		for _, o := range hist {
			if p := o.Proposal; p != nil && o.PR != nil && p.Target.Namespace == inc.Symptom.Target.Namespace &&
				!p.At.Before(now.Add(-window)) && !p.At.After(now) {
				n++
			}
		}
		return n
	}
	for _, e := range g.Check(d, tried, opened) {
		if e.Action == decide.StormAction {
			why := i18n.T("srv.storm-limit", e.Count, e.Window.String())
			d.Reason = joinReasonCN(d.Reason, why)
			if d.Mitigation != nil {
				d.Mitigation.Reason = joinReasonCN(d.Mitigation.Reason, why)
			}
			escalated(ctx, inc.ID, trace.Escalation{Kind: EscalateStorm, Action: e.Action, Count: e.Count, To: e.To})
			continue
		}
		rung := i18n.T("srv.rung-human")
		if e.To == decide.RungMitigation {
			rung = i18n.T("srv.rung-mitigation")
		}
		why := i18n.T("srv.repeat-limit", e.Action, e.Count, e.Window.String(), rung)
		if e.Track == contract.TrackMitigation {
			d.Mitigation.Reason = joinReasonCN(d.Mitigation.Reason, why)
		} else {
			d.Reason = joinReasonCN(d.Reason, why)
		}
		escalated(ctx, inc.ID, trace.Escalation{Kind: EscalateRepeat, Action: e.Action, Track: e.Track, Count: e.Count, To: e.To})
	}
}

// crashLooping: inc's steps faulted at the restart intensity: it is handed to a human (report only, outcome
// recorded) instead of being retried every pass. true = handed over (the caller skips the step).
func (s *Server) crashLooping(ctx context.Context, r *Report, inc port.Incident, now time.Time) bool {
	n, at := supervise.AtLimit(supervise.Incident, inc.ID)
	if !at {
		return false
	}
	inc.State, inc.UpdatedAt = StateReportOnly, now
	o := outcome(inc, contract.OutcomeReportOnly, now, i18n.T("srv.crash-loop", n))
	inc.Outcome = &o
	if s.put(ctx, r, inc) {
		r.Skipped = append(r.Skipped, inc.ID+": "+o.Note)
		s.sink.Lock()
		s.record(ctx, r, o)
		s.sink.Unlock()
	}
	escalated(ctx, inc.ID, trace.Escalation{Kind: EscalateIntensity, Count: n, To: decide.RungHuman})
	return true
}

// guard: one incident's step behind the safety net (a panic → an error of the report, recorded in the trace of ctx);
// an incident at its restart intensity is handed to a human instead.
func (s *Server) guard(ctx context.Context, r *Report, inc port.Incident, now time.Time, fn func()) {
	if s.crashLooping(ctx, r, inc, now) {
		return
	}
	defer supervise.Recover(ctx, supervise.Incident, inc.ID, s.onFault(ctx, r, inc.ID, now))
	fn()
}

// onFault: a step's panic → an error of the report, and (dead letters on) a failure of the incident.
func (s *Server) onFault(ctx context.Context, r *Report, id string, now time.Time) func(error) {
	return func(f error) { r.fail(f); s.failed(ctx, r, id, f, now) }
}

// failed: a step of incident id failed (already an error of the report). With dead letters on, the failure is counted
// on the stored incident; at the policy's bound it is parked: report only for a human, outcome recorded, traced and
// counted — no longer retried every pass.
func (s *Server) failed(ctx context.Context, r *Report, id string, err error, now time.Time) {
	if s.d.DeadLetters == nil {
		return
	}
	ctx = context.WithoutCancel(ctx) // a diagnosis cancelled at pass_max is a failure too
	cur, gerr := s.d.Store.GetIncident(ctx, id)
	if gerr != nil || cur == nil {
		return
	}
	inc, park, n := s.d.DeadLetters.Failed(*cur, err, now)
	if inc == nil || park == "" {
		if inc != nil {
			s.put(ctx, r, *inc)
		}
		return
	}
	inc.State, inc.UpdatedAt = StateReportOnly, now
	o := outcome(*inc, contract.OutcomeReportOnly, now, park)
	inc.Outcome = &o
	if s.put(ctx, r, *inc) {
		r.Skipped = append(r.Skipped, id+": "+park)
		s.sink.Lock()
		s.record(ctx, r, o)
		s.sink.Unlock()
	}
	escalated(ctx, id, trace.Escalation{Kind: EscalateDeadLetter, Count: n, To: decide.RungHuman})
}

var (
	emu         sync.Mutex
	escalations = map[[2]string]int64{}
)

func escalated(ctx context.Context, _ string, e trace.Escalation) {
	trace.FromContext(ctx).Escalation(e)
	emu.Lock()
	escalations[[2]string{e.Kind, e.To}]++
	emu.Unlock()
}

// WriteRestartMetrics: the escalation counters in the Prometheus text format (served on /metrics by `remedy serve`).
func WriteRestartMetrics(w io.Writer) error {
	emu.Lock()
	keys := make([][2]string, 0, len(escalations))
	for k := range escalations {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+keys[i][1] < keys[j][0]+keys[j][1] })
	out := "# HELP remedy_escalations_total Actions stopped by the repeat-fix limit and incidents handed over at the restart intensity.\n" +
		"# TYPE remedy_escalations_total counter\n"
	for _, k := range keys {
		out += fmt.Sprintf("remedy_escalations_total{kind=%q,to=%q} %d\n", k[0], k[1], escalations[k])
	}
	emu.Unlock()
	_, err := io.WriteString(w, out)
	return err
}
