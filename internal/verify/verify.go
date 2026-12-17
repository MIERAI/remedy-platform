// Package verify: effect confirmation after a fix goes live (design §6.3). For an incident in merged /
// verifying with LiveAt set, the proposal's VerifySpec is evaluated periodically; the condition must hold
// continuously for `hold` (default 1h) before `within` (counted from LiveAt) expires → resolved. The
// deadline passing first → not-effective, and the incident goes back to diagnosing with the fix in
// PreviousFixes / Tried.
//
// A spec may also name a cause signal (VerifySpec.Cause): resolved then needs the symptom AND the cause
// signal to hold. The symptom held but the cause did not (a leak whose limit was raised: no OOM for a
// while, heap still growing) → mitigated, and the incident is re-diagnosed for the cause. A fix marked
// VerifySpec.Mitigation is mitigated as soon as the symptom has held: it buys time, it never resolves.
package verify

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/supervise"
)

// Incident states this package reads and writes (design §6.4).
const (
	StateMerged       = "merged"
	StateVerifying    = "verifying"
	StateResolved     = "resolved"
	StateNotEffective = "not-effective"
	StateMitigated    = "mitigated"
	StateDiagnosing   = "diagnosing"
	StateDiagnosed    = "diagnosed"
)

// DefaultHold: how long the condition must hold when the spec does not say.
const DefaultHold = time.Hour

// Verifier evaluates verify specs.
type Verifier struct {
	Sources port.Sources
	Hold    HoldState
	// Overrides (lab / tests): replace the spec's hold / within when > 0.
	HoldOverride   time.Duration
	WithinOverride time.Duration
	Now            func() time.Time
	// Trigger: the post-action check (design §6.3): an incident born from an alert is resolved / mitigated only
	// when that alert has stopped firing too — the verify query alone can hold while the triggering signal
	// persists (the fix acted on something else). At the deadline that is not-effective.
	Trigger bool
	// Health: the workload health check (HealthChecker; verifycheck.Health): a root fix of a Kubernetes workload is resolved only while no
	// other symptom of the same workload persists or appears; the symptom gone but the workload still unhealthy →
	// mitigated (partial), re-diagnosed with what was seen. nil = off.
	Health HealthChecker
	// Regression: the post-merge regression watch (RegressionWatcher; verifycheck.Regression): new alerts in the namespace since the fix went
	// live, held for the hold window → regressed (re-diagnosed; the server proposes a revert).
	Regression RegressionWatcher
	// Concurrent: other changes that went live in the same namespace between from and to (the server answers from its
	// store). The regression watch attributes new alerts to this fix only when it was the only change: with several
	// writers the attribution is a guess (STRATUS' TNR assumes mutual exclusion of writers for the same reason).
	Concurrent func(ctx context.Context, inc port.Incident, from, to time.Time) ([]string, error)
	// Remaining: for a resync that had to remove fields set out of band (fields.remove), the ones still live (the
	// server answers from kube_state). Resolved only when none remain; the alert gone with the fields still there →
	// mitigated (a server-side-apply sync keeps fields it does not own). nil = not checked.
	Remaining func(ctx context.Context, inc port.Incident, fields []string) ([]string, error)
	// Discriminating (verify.discriminating; discriminate.go): a verify query that already held at detection is not
	// counted as evidence (left out of Outcome.Verified, said in the note). Off = as before.
	Discriminating bool
	// Cure (verify.cure; discriminate.go): a resolution records Outcome.Cure (cause_removed / rollout). Off = not
	// recorded.
	Cure bool
	// ResyncCause (the resync_cause part; discriminate.go): a resync names its cause — the object's fields that differ from
	// the repository. When Drifted says the resynced object no longer differs, the resolution records a check of the
	// cause (VerifiedCause; with Cure, cure cause_removed). Off, or Drifted nil = as before.
	ResyncCause bool
	// Drifted: the differences the resynced object (the proposal's kind / name) still has from the repository (the
	// server answers from kube_state); none = the drift is gone.
	Drifted func(ctx context.Context, inc port.Incident) ([]string, error)
	// RevertCause (verify.revert_cause; discriminate.go): a resolved revert-change records a check of the cause when
	// Reverted says the culprit commit's change is gone from the live object. Off, or Reverted nil = as before.
	RevertCause bool
	Reverted    func(ctx context.Context, inc port.Incident) ([]string, error)
	// Timeouts: the supervision bounds of Health and Regression (internal/supervise, kind verify; nil = the default).
	// A crash or overrun is an error of that check.
	Timeouts supervise.Timeouts
}

// TriggerQuery: the triggering alert of an alert-born symptom, as "is it still firing" (> 0 = firing). Identity:
// alertname, namespace, slo, and the target workload's pods instead of the (replaced) pod. "" = not alert-born.
func TriggerQuery(s contract.Symptom) string {
	name := s.Labels["alertname"]
	if s.Source != "prometheus-alerts" || name == "" {
		return ""
	}
	m := []string{fmt.Sprintf("alertname=%q", name), `alertstate="firing"`}
	for _, k := range []string{"namespace", "slo", "deployment", "statefulset", "daemonset", "cronjob"} {
		if v := s.Labels[k]; v != "" {
			m = append(m, fmt.Sprintf("%s=%q", k, v))
		}
	}
	if s.Labels["pod"] != "" && s.Target.Name != "" {
		m = append(m, fmt.Sprintf("pod=~%q", regexp.QuoteMeta(s.Target.Name)+"-.*"))
	}
	return "max(ALERTS{" + strings.Join(m, ",") + "}) or vector(0)"
}

// Decision: the result of one check.
type Decision struct {
	Incident port.Incident     // the incident after the check (state may have changed)
	Changed  bool              // Incident must be stored
	Outcome  *contract.Outcome // set when the check decided (resolved / not-effective): record it in the ledger
	Observed *float64
	Holds    bool // the symptom query's expectation
	// Cause signal (only when the spec has one and the symptom holds).
	CauseObserved *float64
	CauseHolds    bool
	// Health: the workload health check (only when Verifier.Health is set, the change is a root fix and the
	// symptom holds).
	Health *HealthResult
	// Regression: the regression watch (Verifier.Regression).
	Regression *RegressionResult
	Note       string
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now().UTC()
	}
	return time.Now().UTC()
}

// Due: the incident is waiting for verification and its fix is live.
func Due(inc port.Incident, now time.Time) bool {
	return (inc.State == StateMerged || inc.State == StateVerifying) && inc.LiveAt != nil && !now.Before(*inc.LiveAt)
}

// Check evaluates one incident. Incidents that are not due are returned unchanged.
func (v *Verifier) Check(ctx context.Context, inc port.Incident) (Decision, error) {
	now := v.now()
	d := Decision{Incident: inc}
	if !Due(inc, now) {
		return d, nil
	}
	if inc.Proposal == nil || inc.Proposal.Verify == nil {
		return d, fmt.Errorf("verify: incident %s has no verify spec", inc.ID)
	}
	spec := *inc.Proposal.Verify
	hold, within, err := v.windows(spec)
	if err != nil {
		return d, fmt.Errorf("verify: incident %s: %w", inc.ID, err)
	}
	if inc.State == StateMerged {
		d.Incident.State = StateVerifying
		d.Incident.UpdatedAt = now
		d.Changed = true
	}
	deadline := inc.LiveAt.Add(within)

	src, ok := v.Sources.Get(spec.Source)
	if !ok {
		return d, fmt.Errorf("verify: incident %s: unknown source %q", inc.ID, spec.Source)
	}
	query := Template(spec.Query, inc.Symptom)
	res, qerr := src.Query(ctx, port.Query{Source: spec.Source, Expr: query, At: now, Name: "verify"})
	if qerr == nil {
		d.Observed = res.Value
		d.Holds, d.Note, err = Holds(res.Value, spec.Expect)
		if err != nil {
			return d, fmt.Errorf("verify: incident %s: %w", inc.ID, err)
		}
	} else {
		d.Note = "query failed: " + qerr.Error()
	}

	causeErr := error(nil)
	if qerr == nil && d.Holds && spec.Cause != nil {
		d.CauseHolds, causeErr = v.checkCause(ctx, inc, *spec.Cause, now, &d)
		if causeErr != nil {
			return d, causeErr
		}
	}
	triggerOK, triggerNote, triggerChecked := true, "", false
	if tq := TriggerQuery(inc.Symptom); v.Trigger && tq != "" && qerr == nil && d.Holds {
		triggerChecked = true
		res, err := src.Query(ctx, port.Query{Source: spec.Source, Expr: tq, At: now, Name: "verify-trigger"})
		switch {
		case err != nil:
			triggerOK, triggerNote = false, i18n.T("vf.trigger-error")+err.Error()
		case res.Value != nil && *res.Value > 0:
			triggerOK, triggerNote = false, i18n.T("vf.trigger-firing", inc.Symptom.Labels["alertname"])
		}
		d.Note = joinNote(d.Note, triggerNote)
	}
	healthOK, healthValid := true, true
	if v.Health != nil && healthApplies(inc) && qerr == nil && d.Holds && triggerOK {
		hr, err := supervise.Call(ctx, supervise.Verify, "health", v.Timeouts.Of(supervise.Verify), func(ctx context.Context) (HealthResult, error) {
			return v.Health.Check(ctx, src, inc, now)
		})
		switch {
		case err != nil:
			healthOK, healthValid = false, false
			d.Note = joinNote(d.Note, i18n.T("vf.health.error")+err.Error())
		case hr.Checked:
			d.Health = &hr
			healthOK = hr.OK
			if !hr.OK {
				d.Note = joinNote(d.Note, i18n.T("vf.health.bad", strings.Join(hr.Findings, i18n.T("sep.enum"))))
			}
		}
	}
	regressOK, regressValid, regressWait := true, true, false
	if v.Regression != nil {
		rr, err := supervise.Call(ctx, supervise.Verify, "regression", v.Timeouts.Of(supervise.Verify), func(ctx context.Context) (RegressionResult, error) {
			return v.Regression.Check(ctx, src, inc, now)
		})
		switch {
		case err != nil:
			regressValid = false
			d.Note = joinNote(d.Note, i18n.T("vf.regress.error")+err.Error())
		case rr.Checked:
			d.Regression = &rr
			if len(rr.Waiting) > 0 {
				regressWait = true
				d.Note = joinNote(d.Note, i18n.T("vf.regress.waiting", strings.Join(rr.Waiting, ", ")))
			}
			if len(rr.New) > 0 {
				others, err := v.concurrent(ctx, inc, now)
				switch {
				case err != nil:
					regressValid = false
				case len(others) > 0: // several changes went live: whose alerts these are is not known
					rr.Concurrent = others
					d.Note = joinNote(d.Note, i18n.T("vf.regress.concurrent", strings.Join(rr.New, ", "), strings.Join(others, ", ")))
				default:
					regressOK = false
					d.Note = joinNote(d.Note, i18n.T("vf.regress.new", strings.Join(rr.New, ", ")))
				}
			}
		}
	}
	rSince, rHeld, err := v.track(inc.ID+"#regressed", regressValid, !regressOK, now)
	if err != nil {
		return d, err
	}
	if rHeld && now.Sub(rSince) >= hold && !regressOK {
		return v.decide(d, inc, contract.OutcomeRegressed, StateNotEffective, now,
			i18n.T("vf.regressed", hold, strings.Join(d.Regression.New, ", "), d.Regression.Before)), nil
	}
	// pass: everything resolved needs. symptomOK: the symptom alone (for mitigated).
	pass := qerr == nil && d.Holds && triggerOK && healthOK && regressOK && !regressWait && (spec.Cause == nil || d.CauseHolds) && !spec.Mitigation
	symptomOK := qerr == nil && d.Holds && triggerOK

	since, held, err := v.track(inc.ID, qerr == nil, pass, now)
	if err != nil {
		return d, err
	}
	sSince, sHeld, err := v.track(inc.ID+"#symptom", qerr == nil, symptomOK, now)
	if err != nil {
		return d, err
	}
	symptomHeldLong := sHeld && now.Sub(sSince) >= hold
	// a co-located symptom that has persisted as long as the hold window while the triggering symptom stayed gone
	uSince, uHeld, err := v.track(inc.ID+"#unhealthy", qerr == nil && healthValid, symptomOK && !healthOK, now)
	if err != nil {
		return d, err
	}
	partial := symptomHeldLong && uHeld && now.Sub(uSince) >= hold && d.Health != nil && !d.Health.OK

	if pass && held && now.Sub(since) >= hold && !since.Add(hold).After(deadline) {
		remove := removedFields(inc)
		stateChecked := false
		if len(remove) > 0 && v.Remaining != nil {
			still, err := v.Remaining(ctx, inc, remove)
			if err != nil {
				return d, fmt.Errorf("verify %s: fields: %w", inc.ID, err) // retried on the next check
			}
			if len(still) > 0 {
				return v.decide(d, inc, contract.OutcomeMitigated, StateMitigated, now,
					i18n.T("vf.fields-remain", strings.Join(still, ", "))), nil
			}
			stateChecked = true
		}
		var before bool // discriminate.go: the verify query held already at detection
		var beforeAt time.Time
		if v.Discriminating {
			held, ok, at := heldBefore(ctx, src, inc, spec.Source, query, spec.Expect)
			before, beforeAt = held && ok, at
		}
		resyncCause, resyncNote := v.causeGone(ctx, inc)
		d = v.decide(d, inc, contract.OutcomeResolved, StateResolved, now,
			i18n.T("vf.resolved", query, spec.Expect, hold, since.Format(time.RFC3339), causeNote(spec, d)))
		d.Outcome.Note = joinNote(d.Outcome.Note, resyncNote)
		d.Outcome.Verified = []string{contract.VerifiedSymptom}
		if before {
			d.Outcome.Verified = nil
			d.Outcome.Note = joinNote(d.Outcome.Note, nonDiscriminatingNote(beforeAt))
		}
		if triggerChecked {
			d.Outcome.Verified = append(d.Outcome.Verified, contract.VerifiedTrigger)
		}
		if spec.Cause != nil || resyncCause {
			d.Outcome.Verified = append(d.Outcome.Verified, contract.VerifiedCause)
		}
		if d.Health != nil && d.Health.Checked {
			d.Outcome.Verified = append(d.Outcome.Verified, contract.VerifiedHealth)
		}
		if stateChecked {
			d.Outcome.Verified = append(d.Outcome.Verified, contract.VerifiedState)
		}
		if v.Cure {
			d.Outcome.Cure = cure(ctx, src, spec.Source, inc, spec.Cause != nil || resyncCause, now)
		}
		d.Incident.Outcome = d.Outcome
		return d, nil
	}
	if partial {
		return v.decide(d, inc, contract.OutcomeMitigated, StateMitigated, now,
			i18n.T("vf.partial", query, spec.Expect, hold, strings.Join(d.Health.Findings, i18n.T("sep.enum")))), nil
	}
	if spec.Mitigation && symptomHeldLong {
		return v.decide(d, inc, contract.OutcomeMitigated, StateMitigated, now,
			mitigatedNote(inc, query, spec.Expect, hold)), nil
	}
	if now.After(deadline) {
		if symptomHeldLong && d.Health != nil && !d.Health.OK {
			return v.decide(d, inc, contract.OutcomeMitigated, StateMitigated, now,
				i18n.T("vf.partial", query, spec.Expect, hold, strings.Join(d.Health.Findings, i18n.T("sep.enum")))), nil
		}
		if symptomHeldLong && spec.Cause != nil {
			return v.decide(d, inc, contract.OutcomeMitigated, StateMitigated, now,
				i18n.T("vf.mitigated-cause", within, query, spec.Expect, causeNote(spec, d))), nil
		}
		note := i18n.T("vf.not-effective", within, query, spec.Expect, hold)
		if d.Note != "" {
			note += i18n.T("vf.last", d.Note)
		}
		return v.decide(d, inc, contract.OutcomeNotEffective, StateNotEffective, now, note), nil
	}
	return d, nil
}

// track keeps the "since when has cond held" mark for key; a failed query (valid=false) neither breaks
// nor extends it.
func (v *Verifier) track(key string, valid, cond bool, now time.Time) (time.Time, bool, error) {
	since, held := v.Hold.Get(key)
	switch {
	case !valid:
	case cond && !held:
		since, held = now, true
		if err := v.Hold.Set(key, now); err != nil {
			return since, held, err
		}
	case !cond && held:
		held = false
		if err := v.Hold.Clear(key); err != nil {
			return since, held, err
		}
	}
	return since, held, nil
}

func (v *Verifier) checkCause(ctx context.Context, inc port.Incident, c contract.VerifyCheck, now time.Time, d *Decision) (bool, error) {
	src, ok := v.Sources.Get(c.Source)
	if !ok {
		return false, fmt.Errorf("verify: incident %s: unknown cause source %q", inc.ID, c.Source)
	}
	q := Template(c.Query, inc.Symptom)
	res, err := src.Query(ctx, port.Query{Source: c.Source, Expr: q, At: now, Name: "verify-cause"})
	if err != nil {
		d.Note = joinNote(d.Note, "cause query failed: "+err.Error())
		return false, nil // unknown cause state: not resolved yet
	}
	d.CauseObserved = res.Value
	h, note, err := Holds(res.Value, c.Expect)
	if err != nil {
		return false, fmt.Errorf("verify: incident %s: cause: %w", inc.ID, err)
	}
	d.Note = joinNote(d.Note, "cause "+note)
	return h, nil
}

func causeNote(spec contract.VerifySpec, d Decision) string {
	if spec.Cause == nil {
		return ""
	}
	got := i18n.T("vf.no-data")
	if d.CauseObserved != nil {
		got = fmt.Sprintf("%g", *d.CauseObserved)
	}
	return i18n.T("vf.cause", Template(spec.Cause.Query, contract.Symptom{}), spec.Cause.Expect, got)
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// decide records the outcome; anything but resolved re-opens the incident for diagnosis.
func (v *Verifier) decide(d Decision, inc port.Incident, outcome, state string, now time.Time, note string) Decision {
	d.Outcome = v.outcome(inc, outcome, now, d.Observed, note)
	switch {
	case outcome == contract.OutcomeResolved:
		d.Incident.State = state
		d.Incident.UpdatedAt = now
	case outcome == contract.OutcomeMitigated && IsMitigation(inc):
		d.Incident = EndMitigation(d.Incident, d.Outcome, now)
	default:
		d.Incident = reopen(d.Incident, d.Outcome, now)
	}
	d.Incident.Outcome = d.Outcome
	d.Changed = true
	_ = v.Hold.Clear(inc.ID)
	_ = v.Hold.Clear(inc.ID + "#symptom")
	_ = v.Hold.Clear(inc.ID + "#unhealthy")
	_ = v.Hold.Clear(inc.ID + "#regressed")
	return d
}

// IsMitigation: the incident's current proposal is on the mitigation track (design §6.7).
func IsMitigation(inc port.Incident) bool {
	return inc.Proposal != nil && inc.Proposal.Track == contract.TrackMitigation
}

// tried: the incident with its current proposal remembered as tried. Root fixes count as attempts
// (PreviousFixes); a mitigation is remembered in Tried only (its own limit, propose.MaxMitigations).
func tried(inc port.Incident, o *contract.Outcome) port.Incident {
	if p := inc.Proposal; p != nil {
		if p.Track != contract.TrackMitigation {
			inc.PreviousFixes = append(inc.PreviousFixes, p.ID)
		}
		inc.Tried = append(inc.Tried, contract.PreviousFix{
			Proposal: p.ID, Category: p.Category, Layer: p.Layer, Cause: p.Cause,
			Change: ChangeSummary(p.Change), Outcome: o.State, Note: o.Note, Track: p.Track,
		})
	}
	return inc
}

// EndMitigation: the mitigation track of an incident ended (mitigated, or its PR was rejected): the
// root track continues from the same diagnosis — the incident goes back to diagnosed with the
// mitigation remembered in Tried, and the proposer now proposes the root fix (or reports it). The
// diagnosis is kept on purpose: after a successful mitigation the symptom is gone, so diagnosing again
// would look at a healthy system.
func EndMitigation(inc port.Incident, o *contract.Outcome, now time.Time) port.Incident {
	inc = tried(inc, o)
	inc.State = StateDiagnosed
	inc.Proposal = nil
	inc.PR = nil
	inc.LiveAt = nil
	inc.UpdatedAt = now
	return inc
}

// reopen: back to diagnosing, remembering the fix that did not work and what was observed. A
// mitigation that did not restore service reopens too: the evidence it rested on (e.g. "the symptom
// started right after the rollout") did not hold up, so the diagnosis is redone.
func reopen(inc port.Incident, o *contract.Outcome, now time.Time) port.Incident {
	inc = tried(inc, o)
	inc.State = StateDiagnosing
	inc.Diagnosis = nil
	inc.Proposal = nil
	inc.PR = nil
	inc.LiveAt = nil
	inc.UpdatedAt = now
	return inc
}

func (v *Verifier) outcome(inc port.Incident, state string, now time.Time, observed *float64, note string) *contract.Outcome {
	o := &contract.Outcome{Schema: contract.SchemaOutcome, Incident: inc.ID, State: state, Observed: observed, Note: note, At: now}
	if d := inc.Diagnosis; d != nil {
		o.Shadow = d.Shadow
	}
	if p := inc.Proposal; p != nil {
		o.Proposal, o.Category, o.Layer, o.By, o.Model, o.Entry = p.ID, p.Category, p.Layer, p.Diagnosis.By, p.Diagnosis.Model, p.Diagnosis.Entry
		o.Track, o.Op = p.Track, p.Change.Plugin+"/"+p.Change.Op
	}
	if inc.PR != nil {
		o.PR = inc.PR.URL
		if o.PR == "" {
			o.PR = inc.PR.ID
		}
		o.MergedAt = inc.PR.MergedAt
	}
	if state == contract.OutcomeResolved {
		t := now
		o.VerifiedAt = &t
	}
	return o
}

// ChangeSummary: one line describing a structured change, e.g. "api-factory set 同时抢 = 是 (design.md)".
func ChangeSummary(c contract.FixSpec) string {
	s := c.Plugin + " " + c.Op
	if c.Path != "" {
		s += " " + c.Path
	}
	if c.Value != nil {
		s += fmt.Sprintf(" = %v", c.Value)
	}
	if c.File != "" {
		s += " (" + c.File + ")"
	}
	return s
}

func (v *Verifier) windows(s contract.VerifySpec) (hold, within time.Duration, err error) {
	hold = DefaultHold
	if s.Hold != "" {
		if hold, err = ParseDuration(s.Hold); err != nil {
			return 0, 0, fmt.Errorf("hold: %w", err)
		}
	}
	if s.Within == "" {
		return 0, 0, fmt.Errorf("verify spec without within")
	}
	if within, err = ParseDuration(s.Within); err != nil {
		return 0, 0, fmt.Errorf("within: %w", err)
	}
	if v.HoldOverride > 0 {
		hold = v.HoldOverride
	}
	if v.WithinOverride > 0 {
		within = v.WithinOverride
	}
	return hold, within, nil
}

// ParseDuration: Go durations plus d (days) and w (weeks), e.g. 7d, 1w2d, 36h.
func ParseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	var total time.Duration
	for s != "" {
		i := 0
		for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
			i++
		}
		if i == 0 || i == len(s) {
			break
		}
		unit := s[i]
		if unit != 'd' && unit != 'w' {
			break
		}
		n, err := strconv.ParseFloat(s[:i], 64)
		if err != nil {
			return 0, err
		}
		day := 24 * time.Hour
		if unit == 'w' {
			day *= 7
		}
		total += time.Duration(n * float64(day))
		s = s[i+1:]
	}
	if s == "" {
		if total <= 0 {
			return 0, fmt.Errorf("empty duration")
		}
		return total, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	return total + d, nil
}

var expectRe = regexp.MustCompile(`^\s*(<=|>=|==|!=|<|>)\s*([-+]?(?:\d+\.?\d*|\.\d+)(?:[eE][-+]?\d+)?)\s*$`)

// Holds evaluates an expectation like "< 0.5" on a numeric result. No value (empty result, NaN) does
// not hold: "no data" is not evidence that the symptom is gone.
func Holds(v *float64, expect string) (bool, string, error) {
	m := expectRe.FindStringSubmatch(expect)
	if m == nil {
		return false, "", fmt.Errorf("expect %q: want <op> <number> (op: < <= > >= == !=)", expect)
	}
	want, _ := strconv.ParseFloat(m[2], 64)
	if v == nil {
		return false, "no data", nil
	}
	x := *v
	var ok bool
	switch m[1] {
	case "<":
		ok = x < want
	case "<=":
		ok = x <= want
	case ">":
		ok = x > want
	case ">=":
		ok = x >= want
	case "==":
		ok = x == want
	case "!=":
		ok = x != want
	}
	return ok, fmt.Sprintf("observed %g %s", x, expect), nil
}

var labelVar = regexp.MustCompile(`\$label_([A-Za-z0-9_]+)`)

// Template fills $api, $namespace, $name and $label_<k> (target labels, then symptom labels) like rule
// evidence (contract.RuleEvidence). Specs already templated by the diagnoser pass through unchanged.
func Template(q string, s contract.Symptom) string {
	q = labelVar.ReplaceAllStringFunc(q, func(m string) string {
		k := m[len("$label_"):]
		if v, ok := s.Target.Labels[k]; ok {
			return v
		}
		if v, ok := s.Labels[k]; ok {
			return v
		}
		return m
	})
	r := strings.NewReplacer("$api", s.Target.API, "$namespace", s.Target.Namespace, "$name", s.Target.Name)
	return r.Replace(q)
}

func mitigatedNote(inc port.Incident, query, expect string, hold time.Duration) string {
	if IsMitigation(inc) {
		return i18n.T("vf.mitigated", query, expect, hold)
	}
	return i18n.T("vf.mitigated-fix", query, expect, hold)
}

// concurrent: other changes live in the namespace since just before this fix went live.
func (v *Verifier) concurrent(ctx context.Context, inc port.Incident, now time.Time) ([]string, error) {
	if v.Concurrent == nil || inc.LiveAt == nil {
		return nil, nil
	}
	return v.Concurrent(ctx, inc, inc.LiveAt.Add(-time.Minute), now)
}

// removedFields: the fields a resync proposal had to remove (fields.remove, "+"-joined).
func removedFields(inc port.Incident) []string {
	p := inc.Proposal
	if p == nil || p.Change.Op != "resync" {
		return nil
	}
	r, _ := p.Change.Fields["remove"].(string)
	if r == "" {
		return nil
	}
	return strings.Split(r, "+")
}
