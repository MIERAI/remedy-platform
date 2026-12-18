// Package server: the loop (design §2, §6.4). One pass:
//
//	intake (scanners + webhook inbox) → new incident per fingerprint → context → diagnose →
//	propose / open PR → poll PR state (merged → LiveAt; closed → rejection memory) → verify → ledger
//
// It is written against the port interfaces plus the small Proposer interface below; the concrete
// diagnoser, store, forge, proposer and ledger are wired in by cmd/remedy (see Wiring).
package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/policy"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
	"github.com/MIERAI/remedy-platform/internal/supervise"
	"github.com/MIERAI/remedy-platform/internal/trace"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

// Incident states (design §6.4; admission.State*).
const (
	StateOpen         = admission.StateOpen
	StateDiagnosing   = admission.StateDiagnosing
	StateDiagnosed    = admission.StateDiagnosed
	StateProposed     = admission.StateProposed
	StatePROpen       = admission.StatePROpen
	StateMerged       = admission.StateMerged
	StateVerifying    = admission.StateVerifying
	StateResolved     = admission.StateResolved
	StateNotEffective = admission.StateNotEffective
	StateRejected     = admission.StateRejected
	StateReportOnly   = admission.StateReportOnly
	StateNoFix        = admission.StateNoFix
	StateMitigated    = admission.StateMitigated
)

// AnnotationPreviousFixes: how a re-diagnosis learns which fixes did not work (port.Diagnoser only takes
// the symptom; see the runtime workstream's report). Comma-separated proposal ids.
const AnnotationPreviousFixes = "remedy.previous_fixes"

// AnnotationTried: JSON []contract.PreviousFix — what each earlier fix changed and what verification
// observed, so the diagnoser can reconsider the cause instead of repeating a fix.
const AnnotationTried = contract.AnnotationTried

// DefaultMaxAttempts: fixes tried for one incident before the platform stops proposing and hands it
// to a human (each attempt is a real merge + deploy + verify window).
const DefaultMaxAttempts = 2

// Proposer: diagnosed incident → proposal → PR. Deduplication by proposal id, rejection memory and the
// per-repo rate limit are its business (design §6.2).
type Proposer interface {
	Propose(ctx context.Context, inc port.Incident) (ProposeResult, error)
}

// ProposeResult: what the propose step did.
type ProposeResult struct {
	Proposal *contract.Proposal
	PR       *port.PR // set when a PR was opened (or an open one for the same proposal id was found)
	// Held: no PR now but maybe later (rate limit, ...): the incident stays `proposed` and is retried.
	Held string
	// ReportOnly: no PR for this incident (rejected before with unchanged evidence, no fixer, ...).
	ReportOnly string
}

// Deps: the parts of the loop.
type Deps struct {
	Scanners  []intake.Scanner
	Context   []port.ContextProvider
	Diagnoser port.Diagnoser
	Proposer  Proposer
	Forge     port.Forge
	Store     port.Store
	Ledger    port.Ledger // optional: outcomes are kept on the incident either way
	Verifier  *verify.Verifier
	// Reviser: optional; one revision of a change the fixer plugin refused (AI diagnoses only).
	Reviser Reviser
	// Reporter: report-only mode writes one human-readable report per diagnosed incident; PR mode (optional, config
	// reports:) one per incident that ends report-only in the proposer (refused change, no landable fix).
	Reporter Reporter
	// Regress: optional; closed incidents become replay fixtures (horizontal.go, design §6.10).
	Regress Regress
	// Horizontal: optional; the horizontal scan after a verified root fix (horizontal.go, design §6.9).
	Horizontal *Horizontal
	// ObsGap: optional; which side an absent SLI is wrong on (obsgap.go, design §6.11).
	ObsGap *ObsGap
	// Admission: optional; which open incidents are diagnosed now, in which order, which wait or end without a
	// diagnosis (the intake extension point, internal/admission; nil = internal/cascade over Options.Cascade / Settle).
	Admission admission.Policy
	// Trace: optional; every diagnosis's inputs and outputs written for replay (trace.go, design §6.27; nil = off).
	Trace *trace.Tracer
	// DeadLetters: optional; an incident whose steps keep failing is parked report-only (restart.go failed; nil = off).
	DeadLetters DeadLetterPolicy
	// RevertReview: optional; the review of the regression watch's reverts (revertreview.go; nil = off).
	RevertReview *RevertReview
	// MaxAttempts: see DefaultMaxAttempts (0 = default, < 0 = no limit).
	MaxAttempts int
	Log         *slog.Logger
	Now         func() time.Time
}

// Options: loop behaviour.
type Options struct {
	Interval time.Duration // between passes (serve)
	// LiveAfter: LiveAt = merge time + LiveAfter. LiveManual: LiveAt is only set by `remedy live`.
	LiveAfter  time.Duration
	LiveManual bool
	// LedgerCases (ledger.cases; default off): every outcome goes to the ledger with its case — the symptom as the
	// diagnoser saw it, marked with DataClass (ledgercase.go). Off: outcomes only, as before.
	LedgerCases bool
	DataClass   string
	// ReportOnly: intake, diagnose (rules + AI), record and write a report — never propose, never touch
	// a forge (no PR, no comment). Proposer, Forge and Verifier are not needed and are never called.
	ReportOnly bool
	// Settle: alerts (complete scanners) are diagnosed only after firing this long; see AlertsConfig.Settle.
	Settle time.Duration
	// Workers: diagnoses run at the same time (0 / 1 = one after the other). locks.go.
	Workers int
	// Cascade: the default admission policy's options (internal/cascade; zero = root-first order, no hold). Ignored
	// when Deps.Admission is set.
	Cascade Cascade
	// Rescan: while diagnoses run, re-scan the alerts this often and re-order the queue (admission.go; default 20s).
	Rescan time.Duration
	// PassMax: a pass diagnoses for at most this long (default 30m): no admission after it, running diagnoses are
	// cancelled and retried on the next pass.
	PassMax time.Duration
	// PolicyTier: the action policy tier, written into every incident record (port.Incident.PolicyTier; "" = default).
	PolicyTier decide.Tier
	// Allow: the operator's allow-list of actions (action_policy.allow; nil = off): applied once more to the finished
	// diagnosis (decide.AllowPolicy.Final), so a rule's own fix, the drift reconciliation's resync and a mitigation go
	// through it too.
	Allow *decide.AllowPolicy
	// Repeat: the repeat-fix limit and its escalation ladder (restart_limit.repeat, restart.go; nil = off).
	Repeat *decide.RepeatLimit
	// Ops: the op table of the safety gate (safety_policy; nil = policy.DefaultOps).
	Ops *policy.Ops
	// Timeouts: the supervision bounds of the loop's plugin calls (context providers, scanners; supervise.go; nil = the
	// defaults).
	Timeouts supervise.Timeouts
}

// Reporter writes the report of a diagnosed incident (report-only mode).
type Reporter interface {
	// Report writes the report and returns where it went.
	Report(ctx context.Context, inc port.Incident) (string, error)
	// Closed notes that the incident ended (its symptom went away).
	Closed(ctx context.Context, inc port.Incident, at time.Time, note string) error
}

// Server runs passes of the loop.
type Server struct {
	d    Deps
	o    Options
	mu   sync.Mutex
	pass sync.Mutex
	sink sync.Mutex // concurrent diagnoses: ledger, reports, fixtures, gaps one at a time
	in   []contract.Symptom
}

// New checks the dependencies. In report-only mode the proposer, forge and verifier are dropped even
// when given, so nothing on that path can be reached.
func New(d Deps, o Options) (*Server, error) {
	var missing []string
	if d.Store == nil {
		missing = append(missing, "store")
	}
	if d.Diagnoser == nil {
		missing = append(missing, "diagnoser")
	}
	if o.ReportOnly {
		d.Proposer, d.Forge, d.Verifier = nil, nil, nil
		if d.Reporter == nil {
			missing = append(missing, "reporter")
		}
	} else {
		if d.Proposer == nil {
			missing = append(missing, "proposer")
		}
		if d.Forge == nil {
			missing = append(missing, "forge")
		}
		if d.Verifier == nil {
			missing = append(missing, "verifier")
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("server: missing %s", strings.Join(missing, ", "))
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if o.Interval <= 0 {
		o.Interval = time.Minute
	}
	d.Store = tierStore{Store: d.Store, tier: o.PolicyTier.Name()}
	srv := &Server{d: d, o: o}
	if d.Verifier != nil && d.Verifier.Concurrent == nil {
		d.Verifier.Concurrent = srv.concurrentChanges
	}
	return srv, nil
}

// Accept queues symptoms for the next pass (the Alertmanager webhook's sink).
func (s *Server) Accept(_ context.Context, ss []contract.Symptom) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.in) > 10000 {
		return errors.New("server: inbox full")
	}
	s.in = append(s.in, ss...)
	return nil
}

// Report: what one pass did (for logs and `remedy once`).
type Report struct {
	Symptoms  int
	Opened    []string // new incident ids
	PRs       []string // PRs opened
	Reports   []string // report-only mode: reports written
	Outcomes  []contract.Outcome
	Errors    []string
	Skipped   []string          // incidents closed without a diagnosis, with why
	Incidents map[string]string // id → state after the pass (only touched ones)
	Fixtures  []string          // regression fixtures written (closed incidents)
	Scans     []string          // horizontal scan reports written
	Gaps      []string          // SLI gap reports written (obsgap.go)
	Held      []string          // incidents held behind a root candidate this pass: "<id> → <root>" (cascade.go)
}

func (r *Report) touch(inc port.Incident) {
	if r.Incidents == nil {
		r.Incidents = map[string]string{}
	}
	r.Incidents[inc.ID] = inc.State
}

func (r *Report) fail(err error) { r.Errors = append(r.Errors, err.Error()) }

// Run passes until ctx ends.
func (s *Server) Run(ctx context.Context) error {
	t := time.NewTicker(s.o.Interval)
	defer t.Stop()
	peek := time.NewTicker(s.rescanEvery()) // between passes: a new alert starts the next pass at once (admission.go)
	defer peek.Stop()
	for {
		r, err := s.once(ctx)
		if err != nil {
			s.d.Log.Error("pass", "err", err)
		} else {
			s.d.Log.Info("pass", "symptoms", r.Symptoms, "opened", len(r.Opened), "prs", len(r.PRs), "outcomes", len(r.Outcomes), "skipped", len(r.Skipped), "held", len(r.Held), "errors", len(r.Errors))
		}
	wait:
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				break wait
			case <-peek.C:
				if s.newWork(ctx) {
					break wait
				}
			}
		}
	}
}

// once: Once behind the safety net (a panic the incident guards did not catch ends this pass, not the process).
func (s *Server) once(ctx context.Context) (r Report, err error) {
	defer supervise.Recover(ctx, supervise.Incident, "pass", func(f error) { err = f })
	return s.Once(ctx)
}

// Once runs one pass. Errors on single incidents are collected in the report; the returned error is
// for failures that stop the pass (the store).
func (s *Server) Once(ctx context.Context) (Report, error) {
	s.pass.Lock()
	defer s.pass.Unlock()
	var r Report
	now := s.d.Now().UTC()

	// 1. intake
	sc, err := s.intake(ctx, &r, now)
	if err != nil {
		return r, err
	}

	// 2. diagnose (new, reopened after not-effective, or interrupted): workers pull from a root-first queue that a
	// re-scan refreshes while diagnoses run (admission.go)
	if sc, err = s.diagnosePhase(ctx, &r, now, sc); err != nil {
		return r, err
	}
	active, complete := sc.active, sc.complete

	if !s.o.ReportOnly {
		if err := s.act(ctx, &r, now); err != nil {
			return r, err
		}
	}

	// 6. no-fix incidents (and, in report-only mode, reported ones) end when their symptom is gone
	if complete && len(s.d.Scanners) > 0 {
		states := []string{StateNoFix, StateReportOnly} // report-only: reported ones in report-only mode, correlated ones always
		todo, err := s.d.Store.ListByState(ctx, states...)
		if err != nil {
			return r, fmt.Errorf("store: %w", err)
		}
		for _, inc := range todo {
			if inc.State == StateReportOnly && !s.o.ReportOnly && !admission.Correlated(inc) && !admission.DeadLettered(inc) {
				continue
			}
			if admission.FromCompleteScanner(inc.Symptom) && !active[inc.Symptom.Fingerprint] {
				s.guard(ctx, &r, inc, now, func() { s.symptomGone(ctx, &r, inc, now, i18n.T("srv.symptom-gone")) })
			}
		}
	}
	sort.Strings(r.Opened)
	return r, nil
}

// act: the steps that change things outside the platform (PRs) and follow them up.
func (s *Server) act(ctx context.Context, r *Report, now time.Time) error {
	// 3. propose (diagnosed, or held back last time)
	todo, err := s.d.Store.ListByState(ctx, StateDiagnosed, StateProposed)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	locks, err := s.targetLocks(ctx)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	for _, inc := range todo {
		if other := locks.busy(inc); other != "" {
			r.Held = append(r.Held, inc.ID+" ⏸ "+other) // another fix on the same object is in flight: next pass
			continue
		}
		s.guard(ctx, r, inc, now, func() { s.propose(ctx, r, inc, now) })
		if got, err := s.d.Store.GetIncident(ctx, inc.ID); err == nil && got != nil {
			locks.add(*got)
		}
	}

	// 4. PR state
	todo, err = s.d.Store.ListByState(ctx, StatePROpen)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	for _, inc := range todo {
		s.guard(ctx, r, inc, now, func() { s.pollPR(ctx, r, inc, now) })
	}

	// 5. verify
	todo, err = s.d.Store.ListByState(ctx, StateMerged, StateVerifying)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	for _, inc := range todo {
		if !verify.Due(inc, now) {
			continue
		}
		var err error
		s.guard(ctx, r, inc, now, func() { err = s.verify(ctx, r, inc, now) })
		if err != nil {
			return err
		}
	}
	s.reviewReverts(ctx, r, now) // revertreview.go: the review of the regression watch's reverts; no-op when off

	return nil
}

// verify: one due incident through the verifier; the error stops the pass (the store).
func (s *Server) verify(ctx context.Context, r *Report, inc port.Incident, now time.Time) error {
	d, err := s.d.Verifier.Check(ctx, inc)
	if err != nil {
		r.fail(err)
		return nil
	}
	if d.Changed {
		if err := s.d.Store.PutIncident(ctx, d.Incident); err != nil {
			return fmt.Errorf("store: %w", err)
		}
		r.touch(d.Incident)
	}
	if d.Outcome != nil {
		d.Outcome.Cost = d.Incident.Cost
		s.record(ctx, r, *d.Outcome)
		if d.Outcome.State == contract.OutcomeResolved && d.Outcome.Track != contract.TrackMitigation {
			s.horizontal(ctx, r, d.Incident, now)
		}
		if d.Outcome.State == contract.OutcomeRegressed {
			s.openRevert(ctx, r, inc, d)
		}
	}
	return nil
}

func (s *Server) maxAttempts() int {
	switch {
	case s.d.MaxAttempts == 0:
		return DefaultMaxAttempts
	case s.d.MaxAttempts < 0:
		return 0
	}
	return s.d.MaxAttempts
}

func (s *Server) put(ctx context.Context, r *Report, inc port.Incident) bool {
	if err := s.d.Store.PutIncident(ctx, inc); err != nil {
		r.fail(fmt.Errorf("store %s: %w", inc.ID, err))
		return false
	}
	r.touch(inc)
	return true
}

func (s *Server) diagnose(ctx context.Context, r *Report, inc port.Incident, now time.Time) {
	ctx, traceEnd := s.traceBegin(ctx, inc, now) // trace.go: no-op when off
	defer func() { traceEnd(&inc) }()
	defer supervise.Recover(ctx, supervise.Incident, inc.ID, s.onFault(ctx, r, inc.ID, now)) // before traceEnd: the fault is in the trace
	if s.crashLooping(ctx, r, inc, now) {                                                    // restart.go: at its restart intensity: a human's
		return
	}
	sy := inc.Symptom
	// The evaluation time of this diagnosis (contract.AnnotationEvalAt): now, unless the symptom was handed in
	// pinned and this is its first diagnosis (a replay sees the live instant). A re-diagnosis always looks again.
	pinned := sy.Annotations[contract.AnnotationEvalPinned] != "" && sy.Annotations[contract.AnnotationEvalAt] != ""
	if !pinned || len(inc.PreviousFixes) > 0 || len(inc.Tried) > 0 {
		sy.Annotations = withAnnotation(sy.Annotations, contract.AnnotationEvalAt, s.d.Now().UTC().Format(time.RFC3339))
	}
	for _, c := range s.d.Context {
		if err := s.enrich(ctx, c, &sy); err != nil { // supervise.go
			r.fail(fmt.Errorf("context %s: %w", inc.ID, err)) // diagnose with what we have
		}
	}
	if len(inc.PreviousFixes) > 0 || len(inc.Tried) > 0 {
		ann := map[string]string{}
		for k, v := range sy.Annotations {
			ann[k] = v
		}
		if len(inc.PreviousFixes) > 0 {
			ann[AnnotationPreviousFixes] = strings.Join(inc.PreviousFixes, ",")
		}
		if len(inc.Tried) > 0 {
			if b, err := json.Marshal(inc.Tried); err == nil {
				ann[AnnotationTried] = string(b)
			}
		}
		sy.Annotations = ann
	}
	inc.Symptom = sy
	if max := s.maxAttempts(); max > 0 && len(inc.PreviousFixes) >= max {
		inc.State, inc.UpdatedAt = StateReportOnly, now
		o := outcome(inc, contract.OutcomeReportOnly, now, i18n.T("srv.tried-all", len(inc.PreviousFixes), strings.Join(inc.PreviousFixes, ", ")))
		inc.Outcome = &o
		if s.put(ctx, r, inc) {
			s.sink.Lock()
			defer s.sink.Unlock()
			s.record(ctx, r, o)
		}
		return
	}
	if s.d.Regress != nil && sy.Source != SourceHorizontalScan {
		err := func() error {
			s.sink.Lock()
			defer s.sink.Unlock()
			return s.d.Regress.Begin(ctx, inc.ID, sy, now)
		}()
		if err != nil {
			r.fail(fmt.Errorf("regression %s: %w", inc.ID, err)) // the diagnosis goes on
		}
	}
	if inc.State != StateDiagnosing {
		inc.State, inc.UpdatedAt = StateDiagnosing, now
		if !s.put(ctx, r, inc) {
			return
		}
	}
	d, err := s.d.Diagnoser.Diagnose(ctx, sy)
	if err != nil {
		r.fail(fmt.Errorf("diagnose %s: %w", inc.ID, err)) // stays diagnosing: retried next pass
		s.failed(ctx, r, inc.ID, err, now)                 // dead letters on: counted, parked at the bound
		return
	}
	reconcileDrift(&d, sy)        // ai.go: the drift reconciliation (design §6.16)
	s.check(ctx, r, inc, &d, now) // restart.go: the kernel's safety gate (policy.Check)
	inc.Diagnosis, inc.UpdatedAt = &d, now
	inc.Cost = inc.Cost.Add(d.Cost)
	s.sink.Lock() // the rest writes the ledger, reports and gap incidents: one diagnosis at a time
	defer s.sink.Unlock()
	s.obsGap(ctx, r, inc, now)
	if s.o.ReportOnly {
		s.reportOnly(ctx, r, inc, now)
		return
	}
	// mitigate first (design §6.7): a mitigation that may become a PR keeps the incident in the loop even
	// when the root track alone would only be reported (L3 code, report-only gate) or has no fix.
	mitigate := d.Conclusion != nil && propose.MitigationTried(inc.Tried) < propose.MaxMitigations
	if mitigate {
		mitigate, _ = propose.MitigationEligible(d)
	}
	switch {
	case d.Conclusion == nil || (d.ReportOnly && !mitigate):
		inc.State = StateReportOnly
		o := outcome(inc, contract.OutcomeReportOnly, now, firstNonEmpty(d.Reason, i18n.T("srv.no-conclusion")))
		inc.Outcome = &o
		if s.put(ctx, r, inc) {
			s.record(ctx, r, o)
		}
	case d.Conclusion.Layer == contract.L0NoFix && !mitigate && (d.Fix == nil || d.ReportOnly): // a fix that passed the gate (a live op, §6.42) is proposed
		inc.State = StateNoFix // nothing to fix: ends when the symptom goes (outcome no-fix)
		s.put(ctx, r, inc)
	case d.Fix == nil && !mitigate:
		// a cause that needs a change, but no fix the platform can land: close now with a report for a human
		// (design §6.4) — never left open like an L0 conclusion
		inc.State = StateReportOnly
		o := outcome(inc, contract.OutcomeReportOnly, now, firstNonEmpty(joinReasonCN(
			i18n.T("srv.no-landable-fix", d.Conclusion.Category, d.Conclusion.Layer), d.Reason)))
		inc.Outcome = &o
		if s.put(ctx, r, inc) {
			s.record(ctx, r, o)
		}
	default:
		inc.State = StateDiagnosed
		s.put(ctx, r, inc)
	}
}

// endReport: PR mode with a reporter (config reports:) — the human-readable report of an incident that ended
// report-only in the proposer (a refused change, no landable fix): what was diagnosed, which change was given up and
// why. Report-only mode writes its reports in reportOnly.
func (s *Server) endReport(ctx context.Context, r *Report, inc port.Incident) {
	if s.d.Reporter == nil || s.o.ReportOnly {
		return
	}
	if p, err := s.d.Reporter.Report(ctx, inc); err != nil {
		r.fail(fmt.Errorf("report %s: %w", inc.ID, err))
	} else {
		r.Reports = append(r.Reports, p)
	}
}

// reportOnly ends a diagnosed incident in report-only mode: state report-only, outcome report-only
// (ledger), and the human-readable report. Whatever the diagnosis would have led to is only described.
func (s *Server) reportOnly(ctx context.Context, r *Report, inc port.Incident, now time.Time) {
	inc.State = StateReportOnly
	note := i18n.T("srv.report-only-mode")
	if d := inc.Diagnosis; d != nil && d.Reason != "" {
		note += "; " + d.Reason
	}
	o := outcome(inc, contract.OutcomeReportOnly, now, note)
	inc.Outcome = &o
	if !s.put(ctx, r, inc) {
		return
	}
	if p, err := s.d.Reporter.Report(ctx, inc); err != nil {
		r.fail(fmt.Errorf("report %s: %w", inc.ID, err))
	} else {
		r.Reports = append(r.Reports, p)
	}
	s.record(ctx, r, o)
}

// recheck: the safety gate (check) once more right before proposing — a proposal deferred (PR rate
// limit, a lock on its object) is proposed passes later, when the history the limit counts may have grown (another
// incident opened the same action on the same object meanwhile). A diagnosis that passes is left untouched. A root fix
// stopped now with no mitigation to go on ends report-only for a human (true = ended).
func (s *Server) recheck(ctx context.Context, r *Report, inc *port.Incident, now time.Time) bool {
	if inc.Diagnosis == nil {
		return false
	}
	d := *inc.Diagnosis
	fix, mit := d.Fix != nil && !d.ReportOnly, d.Mitigation != nil && !d.Mitigation.ReportOnly
	s.check(ctx, r, *inc, &d, now)
	if fix == (d.Fix != nil && !d.ReportOnly) && mit == (d.Mitigation != nil && !d.Mitigation.ReportOnly) {
		return false // nothing stopped
	}
	inc.Diagnosis, inc.UpdatedAt = &d, now
	mitigate := propose.MitigationTried(inc.Tried) < propose.MaxMitigations
	if mitigate {
		mitigate, _ = propose.MitigationEligible(d)
	}
	if mitigate || (d.Fix != nil && !d.ReportOnly) {
		return !s.put(ctx, r, *inc) // the rest goes on to the proposer
	}
	inc.State = StateReportOnly
	o := outcome(*inc, contract.OutcomeReportOnly, now, d.Reason+i18n.T("srv.handover"))
	inc.Outcome = &o
	if s.put(ctx, r, *inc) {
		s.record(ctx, r, o)
		s.endReport(ctx, r, *inc)
	}
	return true
}

// Reviser: the diagnoser's one revision of a change the fixer plugin refused (ai.Diagnoser.Revise).
type Reviser interface {
	Revise(ctx context.Context, s contract.Symptom, d contract.Diagnosis, track, refusal string) (*contract.FixSpec, *contract.Mitigation, *contract.Cost, error)
}

// propose: one incident through the proposer. A fixer refusal is terminal for that change (design §6.6): an AI
// diagnosis gets ONE revision (the refusal reason fed back to the model, the same op only); refused again — or
// a rule's change, or no revision — a refused mitigation stays report-only and the root track goes on, a refused
// root fix closes the incident report-only for a human. Never retried pass after pass.
func (s *Server) propose(ctx context.Context, r *Report, inc port.Incident, now time.Time) {
	if admission.DeadLettered(inc) { // safety: a parked incident is never proposed (no proposal, no PR)
		r.fail(fmt.Errorf("propose %s: parked as a dead letter: not proposed", inc.ID))
		return
	}
	if s.bindToRoot(ctx, r, &inc, now) {
		return
	}
	if s.recheck(ctx, r, &inc, now) {
		return
	}
	revised := map[string]bool{}
	var res ProposeResult
	for attempt := 0; ; attempt++ {
		var err error
		res, err = s.d.Proposer.Propose(ctx, inc)
		var ref *propose.Refusal
		if attempt < 4 && errors.As(err, &ref) && inc.Diagnosis != nil {
			d := *inc.Diagnosis
			if !ref.NoOp && !revised[ref.Track] && s.d.Reviser != nil && d.By == "ai" {
				revised[ref.Track] = true
				ok, cost := s.revise(ctx, &d, inc.Symptom, ref)
				inc.Cost = inc.Cost.Add(cost)
				if ok {
					// the revised change goes through the same policy as the first one: the allow-list and the
					// repeat-fix limit (a revision may name other fields, e.g. ones a human must fill)
					s.check(ctx, r, inc, &d, now)
					inc.Diagnosis = &d
					if ref.Track != contract.TrackMitigation && d.Fix == nil {
						inc.State, inc.UpdatedAt = StateReportOnly, now
						o := outcome(inc, contract.OutcomeReportOnly, now, d.Reason+i18n.T("srv.handover"))
						inc.Outcome = &o
						if s.put(ctx, r, inc) {
							s.record(ctx, r, o)
							s.endReport(ctx, r, inc)
						}
						return
					}
					continue // a mitigation the policy made report-only: the root track
				}
			}
			reason := i18n.T("srv.plugin-refused") + ref.Reason
			if ref.NoOp {
				reason = ref.Reason // nothing to apply: not a plugin refusal
			} else if revised[ref.Track] {
				reason = i18n.T("srv.plugin-refused-again") + ref.Reason
			}
			if ref.Track == contract.TrackMitigation && d.Mitigation != nil {
				m := *d.Mitigation
				m.ReportOnly, m.Reason = true, reason
				d.Mitigation = &m
				inc.Diagnosis = &d
				continue // the root track
			}
			inc.Diagnosis = &d
			inc.State, inc.UpdatedAt = StateReportOnly, now
			o := outcome(inc, contract.OutcomeReportOnly, now, reason+i18n.T("srv.handover"))
			inc.Outcome = &o
			if s.put(ctx, r, inc) {
				s.record(ctx, r, o)
				s.endReport(ctx, r, inc)
			}
			return
		}
		if err != nil {
			r.fail(fmt.Errorf("propose %s: %w", inc.ID, err))
			s.failed(ctx, r, inc.ID, err, now)
			return
		}
		break
	}
	if res.Proposal != nil {
		inc.Proposal = res.Proposal
	}
	inc.UpdatedAt = now
	switch {
	case res.ReportOnly != "":
		inc.State = StateReportOnly
		o := outcome(inc, contract.OutcomeReportOnly, now, res.ReportOnly)
		inc.Outcome = &o
		if s.put(ctx, r, inc) {
			s.record(ctx, r, o)
			s.endReport(ctx, r, inc)
		}
	case res.PR != nil:
		inc.PR, inc.State = res.PR, StatePROpen
		if s.put(ctx, r, inc) {
			r.PRs = append(r.PRs, firstNonEmpty(res.PR.URL, res.PR.ID))
		}
	default:
		if inc.State != StateProposed || res.Held != "" {
			inc.State = StateProposed
			s.put(ctx, r, inc)
		}
	}
}

func (s *Server) pollPR(ctx context.Context, r *Report, inc port.Incident, now time.Time) {
	if inc.PR == nil {
		r.fail(fmt.Errorf("incident %s is pr-open without a PR", inc.ID))
		return
	}
	pr, err := s.d.Forge.Get(ctx, inc.PR.Repo, inc.PR.ID)
	if err != nil {
		r.fail(fmt.Errorf("forge %s: %w", inc.ID, err))
		return
	}
	switch pr.State {
	case "merged":
		inc.PR, inc.State, inc.UpdatedAt = &pr, StateMerged, now
		if !s.o.LiveManual {
			at := now
			if pr.MergedAt != nil {
				at = *pr.MergedAt
			}
			live := at.Add(s.o.LiveAfter).UTC()
			inc.LiveAt = &live
		}
		s.put(ctx, r, inc)
	case "closed":
		at := now
		if pr.ClosedAt != nil {
			at = *pr.ClosedAt
		}
		reason := firstNonEmpty(pr.Reason, i18n.T("srv.pr-closed"))
		pr.Reason = reason
		if inc.Proposal != nil {
			if err := propose.RecordRejection(ctx, s.d.Store, *inc.Proposal, pr, at); err != nil {
				r.fail(fmt.Errorf("rejection %s: %w", inc.ID, err))
				return
			}
		}
		inc.PR, inc.State, inc.UpdatedAt = &pr, StateRejected, now
		o := outcome(inc, contract.OutcomeRejected, now, reason)
		inc.Outcome = &o
		if verify.IsMitigation(inc) {
			// a rejected mitigation does not end the incident: the root track goes on (design §6.7)
			o.Note = i18n.T("srv.mit-rejected", reason)
			inc = verify.EndMitigation(inc, &o, now)
			inc.Outcome = &o
		}
		if s.put(ctx, r, inc) {
			s.record(ctx, r, o)
		}
	default:
		if pr.State != inc.PR.State {
			inc.PR = &pr
			s.put(ctx, r, inc)
		}
	}
}

// symptomGone: the symptom of an open incident went away. A no-fix incident is resolved (outcome
// no-fix); in report-only mode a reported incident is closed too — its report-only outcome is already
// recorded, so nothing more goes to the ledger — and the report gets a closing note. A parked incident (a dead letter)
// is closed the same way in either mode.
func (s *Server) symptomGone(ctx context.Context, r *Report, inc port.Incident, now time.Time, note string) {
	switch {
	case inc.State == StateNoFix:
		s.finishNoFix(ctx, r, inc, now, note)
	case inc.State == StateReportOnly && (s.o.ReportOnly || admission.Correlated(inc) || admission.DeadLettered(inc)):
		inc.State, inc.UpdatedAt = StateResolved, now
		if s.put(ctx, r, inc) {
			if admission.Correlated(inc) || s.d.Reporter == nil { // never reported on its own: the lead's report covers it (no reporter: a parked one in PR mode)
				return
			}
			if err := s.d.Reporter.Closed(ctx, inc, now, note); err != nil {
				r.fail(fmt.Errorf("report %s: %w", inc.ID, err))
			}
		}
	}
}

func (s *Server) finishNoFix(ctx context.Context, r *Report, inc port.Incident, now time.Time, note string) {
	inc.State, inc.UpdatedAt = StateResolved, now
	o := outcome(inc, contract.OutcomeNoFix, now, note)
	inc.Outcome = &o
	if s.put(ctx, r, inc) {
		s.record(ctx, r, o)
	}
}

func (s *Server) record(ctx context.Context, r *Report, o contract.Outcome) {
	r.Outcomes = append(r.Outcomes, o)
	if s.d.Ledger == nil {
		s.capture(ctx, r, o)
		return
	}
	if _, err := s.d.Ledger.RecordOutcome(ctx, o, s.outcomeCase(ctx, r, o)); err != nil {
		r.fail(fmt.Errorf("ledger %s: %w", o.Incident, err))
	}
	s.capture(ctx, r, o)
}

// SetLive: `remedy live` — the fix of an incident is live now (or at at).
func SetLive(ctx context.Context, st port.Store, id string, at time.Time) (port.Incident, error) {
	inc, err := st.GetIncident(ctx, id)
	if err != nil {
		return port.Incident{}, err
	}
	if inc == nil {
		return port.Incident{}, fmt.Errorf("no incident %s", id)
	}
	if inc.State != StateMerged && inc.State != StateVerifying {
		return *inc, fmt.Errorf("incident %s is %s, not merged / verifying", id, inc.State)
	}
	at = at.UTC()
	inc.LiveAt, inc.UpdatedAt = &at, time.Now().UTC()
	return *inc, st.PutIncident(ctx, *inc)
}

func outcome(inc port.Incident, state string, now time.Time, note string) contract.Outcome {
	o := contract.Outcome{Schema: contract.SchemaOutcome, Incident: inc.ID, State: state, Note: note, At: now}
	if d := inc.Diagnosis; d != nil {
		o.By, o.Model, o.Entry, o.Shadow = d.By, d.Model, d.Entry, d.Shadow
		if lead, ok := strings.CutPrefix(d.Source, admission.SourceCorrelated); ok {
			o.SharedFrom = lead // the lead's diagnosis: statistics count it there
		}
		if d.Conclusion != nil {
			o.Category, o.Layer = d.Conclusion.Category, d.Conclusion.Layer
		}
	}
	if p := inc.Proposal; p != nil {
		o.Proposal, o.Category, o.Layer = p.ID, p.Category, p.Layer
		o.Track, o.Op = p.Track, p.Change.Plugin+"/"+p.Change.Op
		if p.Diagnosis.By != "" {
			o.By, o.Model, o.Entry = p.Diagnosis.By, p.Diagnosis.Model, p.Diagnosis.Entry
		}
	}
	if inc.PR != nil {
		o.PR = firstNonEmpty(inc.PR.URL, inc.PR.ID)
		o.MergedAt = inc.PR.MergedAt
	}
	o.Cost = inc.Cost
	return o
}

func incidentID(s contract.Symptom) string {
	h := sha256.Sum256([]byte(s.Fingerprint + "\x00" + s.ID))
	return "inc-" + s.StartsAt.UTC().Format("20060102") + "-" + hex.EncodeToString(h[:3])
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// revise asks the reviser once for a new change after a refusal; true = d now carries it (same op only).
func (s *Server) revise(ctx context.Context, d *contract.Diagnosis, sy contract.Symptom, ref *propose.Refusal) (bool, *contract.Cost) {
	type revised struct {
		fix  *contract.FixSpec
		mit  *contract.Mitigation
		cost *contract.Cost
	}
	rv, err := supervise.Call(ctx, supervise.AI, "revise", s.o.Timeouts.Of(supervise.AI), func(ctx context.Context) (revised, error) {
		fix, mit, cost, err := s.d.Reviser.Revise(ctx, sy, *d, ref.Track, ref.Reason)
		return revised{fix, mit, cost}, err
	})
	fix, mit, cost := rv.fix, rv.mit, rv.cost
	note := ""
	switch {
	case err != nil:
		s.d.Log.Info("revise", "proposal", ref.Proposal, "err", err)
		return false, cost
	case ref.Track == contract.TrackMitigation && mit != nil && d.Mitigation != nil && mit.Fix.Op == d.Mitigation.Fix.Op:
		m := *mit
		m.ReportOnly, m.Reason = false, d.Mitigation.Reason // the op passed the mitigation gate already
		if m.Why == "" {
			m.Why = d.Mitigation.Why
		}
		d.Mitigation = &m
		note = i18n.T("srv.note.mitigation")
	case ref.Track == "" && fix != nil && d.Fix != nil && fix.Plugin == d.Fix.Plugin && fix.Op == d.Fix.Op:
		d.Fix = fix
		note = i18n.T("srv.note.fix")
	default:
		return false, cost
	}
	d.Reason = joinReasonCN(d.Reason, i18n.T("srv.revised", note, ref.Reason))
	return true, cost
}

func joinReasonCN(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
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

// tierStore: every incident the server writes carries the action policy tier (set when the record has none: the tier
// an incident was first recorded under stays with it).
type tierStore struct {
	port.Store
	tier string
}

func (t tierStore) PutIncident(ctx context.Context, inc port.Incident) error {
	if inc.PolicyTier == "" {
		inc.PolicyTier = t.tier
	}
	return t.Store.PutIncident(ctx, inc)
}
