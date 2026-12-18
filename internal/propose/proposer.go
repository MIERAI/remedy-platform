package propose

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/live"
	"github.com/MIERAI/remedy-platform/internal/forge/direct"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Action: what Handle did.
type Action string

const (
	ActionNone    Action = "none"    // the diagnosis does not lead to a PR (report-only, L0, ...)
	ActionOpen    Action = "open"    // a PR was opened
	ActionComment Action = "comment" // an open PR for the same proposal exists: fresh evidence commented
	ActionSkip    Action = "skip"    // rejected before and the evidence has not changed significantly
	ActionDefer   Action = "defer"   // rate limit reached: try again later (not dropped)
)

// Result of Handle.
type Result struct {
	Action   Action
	Reason   string // Chinese, for the incident log / notification
	Proposal *contract.Proposal
	PR       *port.PR
}

// Input of Handle.
type Input struct {
	Incident      string
	Symptom       contract.Symptom
	Diagnosis     contract.Diagnosis
	PreviousFixes []string // earlier ineffective proposals for this incident
	// Track: "" = the root fix (Diagnosis.Fix); contract.TrackMitigation = the diagnosis's mitigation.
	Track string
	// ColdStart: the root fix of a diagnosis the accuracy gate's cold start let through (Diagnosis.GateTier cold_start,
	// coldstart.go): only a revert-change with nothing for a human to fill, on the incident's first try, at most
	// MaxColdStartPerDay per repo, opened as a low-trust draft.
	ColdStart bool
}

// Proposer chains the policies: eligible → scope (code level / verify spec) → dedupe → rejection memory → rate limit → open.
// The caller records the returned PR in the store (PutIncident), which is what the rate limit counts.
type Proposer struct {
	Store        port.Store
	Forge        port.Forge
	Fixer        port.Fixer
	MaxPRsPerDay int     // per target repo; 0 = DefaultMaxPRsPerDay
	Tolerance    float64 // rejection memory; 0 = DefaultTolerance
	Now          func() time.Time

	// VerifyDefaults: per-category verify spec templates (user config verify.defaults) for diagnoses
	// without their own verify (AI). A category without any verify spec never gets a PR.
	VerifyDefaults map[string]contract.VerifySpec
	// DiscriminatingVerify (verify.discriminating): a runtime_config proposal whose default would be borrowed from
	// another category gets the triggering alert's recovery instead (DefaultVerifyOpts). Off = as before.
	DiscriminatingVerify bool
	// FallbackVerify (verify.fallback): source / within / hold of the generic check a proposal gets when neither its
	// diagnosis nor any default of its categories brings one (DefaultVerifyFallback). nil = off: no PR, as before.
	FallbackVerify *contract.VerifySpec
	// NoIssues: code-level (L3 / L4) conclusions are reported without an issue draft (propose.issues:
	// false). They never become PRs either way.
	NoIssues bool
	// PartialRevert: a revert-change undoes only the commit's changes inside the conclusion's fix surface (propose.partial_revert).
	PartialRevert bool
	// Fixes: the fix parts, for the fix surface the Opener sends (zero = as before).
	Fixes axisrules.Fixes
	// MitigationDefaults: verify templates for mitigations by op ("*" = any op), user config
	// verify.mitigation. Rule mitigations bring their own.
	MitigationDefaults map[string]contract.VerifySpec
	// Consistency: optional; the target must show the signal the change acts on (consistency.go).
	Consistency *Consistency
	// RoundAfterMerge (verify.revert_review): every root proposal, not only a fieldless one, gets a new round (base-r2,
	// …) when its branch already has a merged PR — a fix given back by the revert review is proposed again as its own
	// PR. Off = as before.
	RoundAfterMerge bool
	// OpGate: optional; per-op precision (gate.OpPrecision): a demoted op is reported, not proposed.
	OpGate interface {
		AllowOp(ctx context.Context, op, track string) (bool, string, error)
	}
	// LiveVerify (live_actions / free_repair, §6.42): source / within / hold of the check a live op gets when neither a
	// default of its categories nor verify.fallback brings one — the triggering alert stops firing. nil = none.
	LiveVerify *contract.VerifySpec
}

func (p *Proposer) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

// Handle runs one diagnosis through the proposal policies.
func (p *Proposer) Handle(ctx context.Context, in Input) (Result, error) {
	now := p.now()
	var prop contract.Proposal
	var err error
	if in.Track == contract.TrackMitigation {
		prop, err = BuildMitigation(in.Incident, in.Symptom, in.Diagnosis, p.MitigationDefaults, now)
		if errors.Is(err, ErrNoProposal) {
			r := Result{Action: ActionNone, Reason: trimNoProposal(err)}
			if prop.ID != "" {
				r.Proposal = &prop
			}
			return r, nil
		}
		if err != nil {
			return Result{}, err
		}
		if prop.Verify == nil { // scope: a mitigation is allowed whatever the root layer, but needs a verify
			return Result{Action: ActionNone, Proposal: &prop, Reason: i18n.T("prop.mit-no-verify", NoVerifyNote(), prop.Change.Op)}, nil
		}
	} else {
		prop, err = Build(in.Incident, in.Symptom, in.Diagnosis, in.PreviousFixes, now)
		if errors.Is(err, ErrNoProposal) {
			_, why := Eligible(in.Diagnosis)
			return Result{Action: ActionNone, Reason: why}, nil
		}
		if err != nil {
			return Result{}, err
		}
		if ok, keep, why := p.scope(&prop, in.Symptom); !ok {
			r := Result{Action: ActionNone, Reason: why}
			if keep {
				r.Proposal = &prop
			}
			return r, nil
		}
	}
	for _, f := range in.PreviousFixes {
		if SameProposal(f, prop.ID) {
			return Result{Action: ActionNone, Proposal: &prop,
				Reason: i18n.T("prop.tried", prop.ID)}, nil
		}
	}
	if why := p.Consistency.CheckCategory(in.Symptom, prop.Category); why != "" {
		return Result{Action: ActionNone, Proposal: &prop, Reason: why}, nil
	}
	if why, err := p.Consistency.Check(ctx, in.Symptom, prop.Change); err != nil {
		return Result{}, err
	} else if why != "" {
		return Result{Action: ActionNone, Proposal: &prop, Reason: why}, nil
	}
	coldStart := in.ColdStart && in.Track != contract.TrackMitigation
	if coldStart {
		if why := ColdStartRefused(prop, in.PreviousFixes, p.Forge); why != "" {
			return Result{Action: ActionNone, Proposal: &prop, Reason: why}, nil
		}
	}
	if p.OpGate != nil {
		ok, why, err := p.OpGate.AllowOp(ctx, prop.Change.Plugin+"/"+prop.Change.Op, prop.Track)
		if err != nil {
			return Result{}, err
		}
		if !ok {
			return Result{Action: ActionNone, Proposal: &prop, Reason: why}, nil
		}
	}
	repo := prop.Target.Repo
	if prop.Change.Plugin == live.Plugin { // applied directly (§6.42): its PR record lives in the namespace's pseudo repository
		repo = direct.Repo(prop.Target.Namespace)
	}
	if repo == "" {
		return Result{}, fmt.Errorf("propose: %s: target has no repo", prop.ID)
	}
	if in.Track != contract.TrackMitigation && (Fieldless(prop.Change) || p.RoundAfterMerge) {
		if prop.ID, err = freeRound(ctx, p.Forge, repo, prop.ID); err != nil {
			return Result{}, err
		}
	}
	open, err := FindOpen(ctx, p.Forge, repo, prop.ID)
	if err != nil {
		return Result{}, err
	}
	if open != nil {
		if err := p.Forge.Comment(ctx, repo, open.ID, CommentBody(prop, now)); err != nil {
			return Result{}, err
		}
		return Result{Action: ActionComment, Reason: i18n.T("prop.comment"), Proposal: &prop, PR: open}, nil
	}
	tol := p.Tolerance
	if tol <= 0 {
		tol = DefaultTolerance
	}
	rej, err := CheckRejection(ctx, p.Store, prop, tol)
	if err != nil {
		return Result{}, err
	}
	if rej.Skip {
		return Result{Action: ActionSkip, Reason: i18n.T("prop.rejected", fmtTime(rej.At), rej.Reason), Proposal: &prop}, nil
	}
	if coldStart {
		n, err := ColdStartPRsSince(ctx, p.Store, repo, now.Add(-24*time.Hour))
		if err != nil {
			return Result{}, err
		}
		if n >= MaxColdStartPerDay {
			return Result{Action: ActionNone, Proposal: &prop, Reason: i18n.T("prop.coldstart-daily", n)}, nil
		}
	}
	ok, n, err := RateLimit(ctx, p.Store, repo, now, p.MaxPRsPerDay)
	if err != nil {
		return Result{}, err
	}
	if !ok {
		return Result{Action: ActionDefer, Reason: i18n.T("prop.ratelimit", n), Proposal: &prop}, nil
	}
	bi := BodyInput{Symptom: in.Symptom}
	if rej.Found {
		bi.Rejection = &rej
	}
	if prop.Change.Plugin == live.Plugin {
		pr, err := (&Opener{Forge: p.Forge, Fixer: p.Fixer, Now: p.now}).Direct(ctx, &prop, repo)
		if err != nil {
			return Result{}, err
		}
		return Result{Action: ActionOpen, Reason: i18n.T("prop.applied", pr.URL), Proposal: &prop, PR: &pr}, nil
	}
	pr, err := (&Opener{Forge: p.Forge, Fixer: p.Fixer, PartialRevert: p.PartialRevert, Fixes: p.Fixes, ColdStart: coldStart}).Open(ctx, prop, bi)
	if err != nil {
		return Result{}, err
	}
	return Result{Action: ActionOpen, Reason: i18n.T("prop.opened", pr.URL), Proposal: &prop, PR: &pr}, nil
}

// trimNoProposal: the reason inside an ErrNoProposal.
func trimNoProposal(err error) string {
	s := err.Error()
	if p := ErrNoProposal.Error() + ": "; len(s) > len(p) && s[:len(p)] == p {
		return s[len(p):]
	}
	return s
}
