package decide

import (
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Repeat-fix limit and escalation ladder (architecture v2 §3 item 4, §5; closed-loop plan §10; Erlang/OTP restart
// intensity): the same action on the same object proposed Limit times within Window — across incidents, including
// "fixed, then the symptom came back" — has not worked; the platform stops proposing it and escalates one rung:
//
//	root fix → the diagnosis's mitigation (a different action) → report only, for a human
//
// The parameters are policy data (config restart_limit.repeat / .storm); the counting of the history is the caller's
// (the loop reads its store), the ladder is here. The ladder's middle rung is data too (Ladder); the storm bound is the
// supervisor's restart intensity over all its children: every PR of one namespace, whatever the action and object.

// RepeatLimit: restart_limit.repeat. nil = off.
type RepeatLimit struct {
	Limit  int           // proposals of one action on one object within Window; the next one escalates (> 0)
	Window time.Duration // (> 0)
	// Actions: per action (<plugin>/<op>) bounds that replace Limit / Window.
	Actions map[string]RepeatBound
	// Ladder: the rungs after a stopped root fix, in order (nil = RungMitigation, RungHuman). [RungHuman] skips the
	// mitigation: a root fix at its limit goes straight to a human.
	Ladder []string
	// Storm: PRs opened in the namespace within Storm.Window, any action on any object; at Storm.Limit nothing more is
	// proposed there, both tracks go to a human (Limit 0 = off).
	Storm RepeatBound
}

// RepeatBound: one action's limit and window.
type RepeatBound struct {
	Limit  int
	Window time.Duration
}

// Rungs of the ladder.
const (
	RungMitigation = "mitigation"
	RungHuman      = "human"
)

// Escalation: one action the limit stopped.
type Escalation struct {
	Action string // <plugin>/<op>
	Track  string // "" = root fix, contract.TrackMitigation
	Count  int    // proposals of it on the object within Window
	Window time.Duration
	To     string // RungMitigation | RungHuman
}

// Bound: the limit and window of action a.
func (p *RepeatLimit) Bound(a string) RepeatBound {
	if b, ok := p.Actions[a]; ok {
		return b
	}
	return RepeatBound{Limit: p.Limit, Window: p.Window}
}

// Apply: the ladder over the finished diagnosis. tried(f, window) = proposals of f's action on f's object within
// window before now. A root fix at its limit is dropped (the root track report only) and the mitigation takes over when
// it is a different action still under its own limit (with a Ladder without that rung the mitigation is report only
// too); a mitigation at its limit is report only. Returns what it stopped (nil = unchanged; nil policy = off).
func (p *RepeatLimit) Apply(d *contract.Diagnosis, tried func(f contract.FixSpec, window time.Duration) int) []Escalation {
	if p == nil || d == nil || d.Conclusion == nil {
		return nil
	}
	var out []Escalation
	over := func(f contract.FixSpec) (Escalation, bool) {
		a := f.Plugin + "/" + f.Op
		b := p.Bound(a)
		if b.Limit <= 0 {
			return Escalation{}, false
		}
		n := tried(f, b.Window)
		return Escalation{Action: a, Count: n, Window: b.Window}, n >= b.Limit
	}
	mitOK := false
	if m := d.Mitigation; m != nil && !m.ReportOnly {

		if e, stop := over(m.Fix); stop {
			e.Track, e.To = contract.TrackMitigation, RungHuman
			mm := *m
			mm.ReportOnly = true
			d.Mitigation = &mm
			out = append(out, e)
		} else {
			mitOK = true
		}
	}
	if f := d.Fix; f != nil && !d.ReportOnly {
		if e, stop := over(*f); stop {
			e.To = RungHuman
			if mitOK && d.Mitigation.Fix.Plugin+"/"+d.Mitigation.Fix.Op != e.Action {
				e.To = RungMitigation
			}
			if e.To == RungMitigation && len(p.Ladder) > 0 && p.Ladder[0] != RungMitigation { // no mitigation rung
				e.To = RungHuman
				mm := *d.Mitigation
				mm.ReportOnly = true
				d.Mitigation = &mm
			}
			d.Fix, d.ReportOnly = nil, true
			out = append(out, e)
		}
	}
	return out
}

// StormAction: Escalation.Action of the storm bound (not one action: every PR of the namespace).
const StormAction = "*"

// StormStop: the storm bound over the finished diagnosis. opened(window) = PRs opened in the incident's namespace within
// window before now. At the bound, a root fix and a mitigation still to be proposed are both report only, for a human.
// Returns what it stopped (nil = unchanged, nothing to propose, or off).
func (p *RepeatLimit) StormStop(d *contract.Diagnosis, opened func(window time.Duration) int) *Escalation {
	if p == nil || p.Storm.Limit <= 0 || d == nil || d.Conclusion == nil {
		return nil
	}
	fix, mit := d.Fix != nil && !d.ReportOnly, d.Mitigation != nil && !d.Mitigation.ReportOnly
	if !fix && !mit {
		return nil
	}
	n := opened(p.Storm.Window)
	if n < p.Storm.Limit {
		return nil
	}
	if mit {
		mm := *d.Mitigation
		mm.ReportOnly = true
		d.Mitigation = &mm
	}
	if fix {
		d.Fix, d.ReportOnly = nil, true
	}
	return &Escalation{Action: StormAction, Count: n, Window: p.Storm.Window, To: RungHuman}
}
