package propose

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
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
	// NoIssues: code-level (L3 / L4) conclusions are reported without an issue draft (propose.issues:
	// false). They never become PRs either way.
	NoIssues bool
	// MitigationDefaults: verify templates for mitigations by op ("*" = any op), user config
	// verify.mitigation. Rule mitigations bring their own.
	MitigationDefaults map[string]contract.VerifySpec
	// Consistency: optional; the target must show the signal the change acts on (consistency.go).
	Consistency *Consistency
	// OpGate: optional; per-op precision (gate.OpPrecision): a demoted op is reported, not proposed.
	OpGate interface {
		AllowOp(ctx context.Context, op, track string) (bool, string, error)
	}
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
			return Result{Action: ActionNone, Proposal: &prop, Reason: fmt.Sprintf("止血: %s(verify.mitigation 里可以给 %s 配默认确认条件)", NoVerifyNote, prop.Change.Op)}, nil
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
		if f == prop.ID {
			return Result{Action: ActionNone, Proposal: &prop,
				Reason: "同一个修法(" + prop.ID + ")已经试过且没有修好, 不再重复提出; 交给人判断"}, nil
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
	if repo == "" {
		return Result{}, fmt.Errorf("propose: %s: target has no repo", prop.ID)
	}
	open, err := FindOpen(ctx, p.Forge, repo, prop.ID)
	if err != nil {
		return Result{}, err
	}
	if open != nil {
		if err := p.Forge.Comment(ctx, repo, open.ID, CommentBody(prop, now)); err != nil {
			return Result{}, err
		}
		return Result{Action: ActionComment, Reason: "同一个提案的 PR 还开着,只追加了证据", Proposal: &prop, PR: open}, nil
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
		return Result{Action: ActionSkip, Reason: fmt.Sprintf("这个提案在 %s 被拒绝过(理由:%s),证据没有明显变化,不再提", fmtTime(rej.At), rej.Reason), Proposal: &prop}, nil
	}
	ok, n, err := RateLimit(ctx, p.Store, repo, now, p.MaxPRsPerDay)
	if err != nil {
		return Result{}, err
	}
	if !ok {
		return Result{Action: ActionDefer, Reason: fmt.Sprintf("目标仓库 24 小时内已经开了 %d 个 PR,达到上限,稍后再开", n), Proposal: &prop}, nil
	}
	bi := BodyInput{Symptom: in.Symptom}
	if rej.Found {
		bi.Rejection = &rej
	}
	pr, err := (&Opener{Forge: p.Forge, Fixer: p.Fixer}).Open(ctx, prop, bi)
	if err != nil {
		return Result{}, err
	}
	return Result{Action: ActionOpen, Reason: "开了 PR " + pr.URL, Proposal: &prop, PR: &pr}, nil
}

// trimNoProposal: the reason inside an ErrNoProposal.
func trimNoProposal(err error) string {
	s := err.Error()
	if p := ErrNoProposal.Error() + ": "; len(s) > len(p) && s[:len(p)] == p {
		return s[len(p):]
	}
	return s
}
