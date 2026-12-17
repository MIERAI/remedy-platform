package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer"
	"github.com/MIERAI/remedy-platform/internal/forge/github"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/gate"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/ledger"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
	"github.com/MIERAI/remedy-platform/internal/store"
)

// DefaultWiring: SQLite store under state/, forges by repo id (absolute path → localgit, owner/name →
// github via gh), fixer plugins (remedy-fixer-<plugin>) from fixers_dir then PATH, the propose policies,
// and the ledger when ledger.repo is set.
func DefaultWiring() Wiring {
	return Wiring{
		Store: func(c *Config) (port.Store, error) {
			if c.State == "" {
				return nil, fmt.Errorf("state: directory for the store is required")
			}
			dir := c.Path(c.State)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
			return store.Open(context.Background(), filepath.Join(dir, "remedy.db"))
		},
		Forge: func(c *Config) (port.Forge, error) {
			return RepoForge{Local: localgit.New(), GitHub: github.New()}, nil
		},
		Proposer: func(c *Config, st port.Store, f port.Forge, srcs port.Sources) (Proposer, error) {
			p := &propose.Proposer{Store: st, Forge: f, Fixer: fixer.New(c.Path(c.FixersDir)), MaxPRsPerDay: c.Limits.PRsPerRepoPerDay,
				VerifyDefaults: c.Verify.Defaults, MitigationDefaults: c.Verify.Mitigation, NoIssues: !c.Propose.IssuesOn(), PartialRevert: c.Propose.PartialRevert, Fixes: c.FixesOf(),
				Consistency: c.consistency(srcs), DiscriminatingVerify: c.Verify.Discriminating,
				FallbackVerify: c.Verify.Fallback.spec(), RoundAfterMerge: c.Verify.RevertReview != nil}
			if op := c.Gate.OpPrecision; op != nil && c.Ledger.Repo != "" {
				p.OpGate = &gate.OpPrecision{Ledger: ledger.New(RepoForge{Local: localgit.New(), GitHub: github.New()}, c.LedgerRepo()),
					Window: op.Window, MinSamples: op.MinSamples, Threshold: op.Threshold}
			}
			return &ProposeAdapter{P: p}, nil
		},
		Ledger: func(c *Config) (port.Ledger, error) {
			if c.Ledger.Repo == "" {
				return nil, nil
			}
			return ledger.New(RepoForge{Local: localgit.New(), GitHub: github.New()}, c.LedgerRepo()), nil
		},
	}
}

// RepoForge routes by repo id: an absolute path is a local git repo, owner/name is GitHub.
type RepoForge struct {
	Local  port.Forge
	GitHub port.Forge
}

func (r RepoForge) pick(repo string) port.Forge {
	if filepath.IsAbs(repo) {
		return r.Local
	}
	return r.GitHub
}

func (r RepoForge) Open(ctx context.Context, repo, branch, title, body, workdir string) (port.PR, error) {
	return r.pick(repo).Open(ctx, repo, branch, title, body, workdir)
}

// OpenDraft: a draft PR on the forge of repo (propose.DraftOpener; both forges open drafts).
func (r RepoForge) OpenDraft(ctx context.Context, repo, branch, title, body, workdir string) (port.PR, error) {
	d, ok := r.pick(repo).(propose.DraftOpener)
	if !ok {
		return port.PR{}, fmt.Errorf("forge for %s cannot open draft PRs", repo)
	}
	return d.OpenDraft(ctx, repo, branch, title, body, workdir)
}

func (r RepoForge) Get(ctx context.Context, repo, id string) (port.PR, error) {
	return r.pick(repo).Get(ctx, repo, id)
}
func (r RepoForge) FindByBranch(ctx context.Context, repo, branch string) (*port.PR, error) {
	return r.pick(repo).FindByBranch(ctx, repo, branch)
}
func (r RepoForge) Comment(ctx context.Context, repo, id, body string) error {
	return r.pick(repo).Comment(ctx, repo, id, body)
}
func (r RepoForge) Checkout(ctx context.Context, repo string) (string, error) {
	return r.pick(repo).Checkout(ctx, repo)
}

// ProposeAdapter: propose.Proposer behind the loop's Proposer interface.
type ProposeAdapter struct{ P *propose.Proposer }

// Propose runs the two tracks of an incident in order (design §6.7): first the mitigation (when the
// diagnosis has one that may become a PR and none was tried yet), then the root fix. A mitigation that
// leads nowhere (no verify, rejected before, refused by the fixer plugin) does not block the root
// track: its reason is carried into the root result.
func (a *ProposeAdapter) Propose(ctx context.Context, inc port.Incident) (ProposeResult, error) {
	if inc.Diagnosis == nil {
		return ProposeResult{}, fmt.Errorf("incident %s has no diagnosis", inc.ID)
	}
	in := propose.Input{Incident: inc.ID, Symptom: inc.Symptom, Diagnosis: *inc.Diagnosis, PreviousFixes: inc.PreviousFixes,
		ColdStart: inc.Diagnosis.GateTier == contract.GateTierColdStart} // coldstart.go: the root track only (Handle)
	var notes []string
	if propose.MitigationTried(inc.Tried) < propose.MaxMitigations {
		if ok, why := propose.MitigationEligible(*inc.Diagnosis); ok {
			mi := in
			mi.Track = contract.TrackMitigation
			res, err := a.P.Handle(ctx, mi)
			switch {
			case err != nil: // a refusal (*propose.Refusal) goes to the loop: one revision, then the root track
				return ProposeResult{}, err // forge / plugin trouble: retried next pass
			case res.Action == propose.ActionOpen || res.Action == propose.ActionComment:
				return ProposeResult{Proposal: res.Proposal, PR: res.PR}, nil
			case res.Action == propose.ActionDefer:
				return ProposeResult{Proposal: res.Proposal, Held: res.Reason}, nil
			default:
				notes = append(notes, i18n.T("wire.mit")+res.Reason)
			}
		} else if inc.Diagnosis.Mitigation != nil {
			notes = append(notes, why)
		}
	}
	res, err := a.P.Handle(ctx, in)
	if err != nil {
		return ProposeResult{}, err
	}
	out := ProposeResult{Proposal: res.Proposal}
	switch res.Action {
	case propose.ActionOpen, propose.ActionComment:
		out.PR = res.PR
	case propose.ActionDefer:
		out.Held = res.Reason
	default: // none, skip
		out.ReportOnly = strings.Join(append(notes, res.Reason), "; ")
		if propose.MitigationTried(inc.Tried) > 0 {
			out.ReportOnly = i18n.T("wire.mitigated", lastMitigation(inc.Tried), out.ReportOnly)
		}
	}
	return out, nil
}

func lastMitigation(tried []contract.PreviousFix) string {
	for i := len(tried) - 1; i >= 0; i-- {
		if tried[i].Track == contract.TrackMitigation {
			return tried[i].Change + " → " + tried[i].Outcome
		}
	}
	return ""
}

// DefaultWiringForge: the forge DefaultWiring builds (repo id → localgit / github), for read-only CLI use.
func DefaultWiringForge() port.Forge { return RepoForge{Local: localgit.New(), GitHub: github.New()} }
