package propose

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/fixer"
	"github.com/MIERAI/remedy-platform/internal/forge/direct"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// ErrFixerRefused: the fixer plugin answered and refused the change (as opposed to a forge / plugin
// failure, which is worth retrying).
var ErrFixerRefused = errors.New("fixer refused the change")

// Refusal: the fixer plugin refused one proposal's change (errors.Is(err, ErrFixerRefused) holds). Terminal for
// that change: the loop may ask the diagnoser once for a revised one, then hands the incident to a human.
type Refusal struct {
	Proposal string
	Track    string // "" = root fix, mitigation
	Reason   string // the plugin's message (Chinese)
	NoOp     bool   // the change is already in place (nothing to apply): a revised change would not help
}

func (r *Refusal) Error() string {
	return fmt.Sprintf("propose: apply %s: %v: %s", r.Proposal, ErrFixerRefused, r.Reason)
}

func (r *Refusal) Unwrap() error { return ErrFixerRefused }

// Opener: forge.Checkout → fixer.Apply → forge.Open. The working copy is always removed; a failure
// before forge.Open leaves nothing on the forge, and forge.Open itself is all-or-nothing.
type Opener struct {
	Forge port.Forge
	Fixer port.Fixer
	// PartialRevert: for a revert-change, tell the gitops plugin the fix surface of the conclusion (propose.partial_revert)
	// so it undoes only the commit's changes inside it. false (default): the whole commit, as always.
	PartialRevert bool
	// Fixes: the fix parts (the fix surface of a place under its switches: axisrules.FixSurfaceIn); zero = as before.
	Fixes axisrules.Fixes
	// ColdStart: open the PR as a low-trust draft (coldstart.go): the title gets the low-trust prefix, the body the
	// warning paragraph, and the forge must open drafts (DraftOpener).
	ColdStart bool
	// Now: the clock of a direct change's PR record (nil = time.Now).
	Now func() time.Time
}

// Direct applies a live op (§6.40) without a repository: the fixer runs it (and writes its audit record), the PR record
// is merged at the moment it was applied (direct.Applied), and the proposal gets the cause check a free session named
// and the fixer's summary (Why). A refusal is a *Refusal, as for a PR.
func (o *Opener) Direct(ctx context.Context, p *contract.Proposal, repo string) (port.PR, error) {
	change := p.Change
	change.Fields = map[string]any{}
	for k, v := range p.Change.Fields {
		change.Fields[k] = v
	}
	change.Fields[ProposalField] = p.ID
	if p.Track != "" {
		change.Fields[TrackField] = p.Track
	}
	resp, err := o.Fixer.Apply(ctx, change.Plugin, "", p.Target, change)
	if err != nil {
		return port.PR{}, fmt.Errorf("propose: apply %s: %w", p.ID, err)
	}
	if !resp.OK {
		return port.PR{}, &Refusal{Proposal: p.ID, Track: p.Track, Reason: resp.Error}
	}
	if c, ok := o.Fixer.(interface {
		Check(proposal string) *contract.VerifyCheck
	}); ok {
		if cc := c.Check(p.ID); cc != nil {
			LiveCause(p, cc)
		}
	}
	p.Why = resp.Summary
	now := time.Now()
	if o.Now != nil {
		now = o.Now()
	}
	return direct.Applied(repo, Branch(p.ID), now), nil
}

// Open lands the proposal's change and opens its PR. The body is rendered after the fixer ran, so it
// can carry the plugin's summary.
func (o *Opener) Open(ctx context.Context, p contract.Proposal, in BodyInput) (pr port.PR, err error) {
	repo := p.Target.Repo
	if repo == "" {
		return port.PR{}, errors.New("propose: target has no repo")
	}
	workdir, err := o.Forge.Checkout(ctx, repo)
	if err != nil {
		return port.PR{}, fmt.Errorf("propose: checkout %s: %w", repo, err)
	}
	defer os.RemoveAll(workdir)
	change := p.Change
	change.Fields = map[string]any{}
	for k, v := range p.Change.Fields {
		change.Fields[k] = v
	}
	change.Fields[ProposalField] = p.ID
	if p.Track != "" {
		change.Fields[TrackField] = p.Track
	}
	if o.PartialRevert && change.Op == "revert-change" {
		if surf := axisrules.FixSurfaceIn(o.Fixes, decide.Where(p.Where)); len(surf) > 0 {
			change.Fields[SurfaceField] = strings.Join(surf, ",")
		}
	}
	resp, err := o.Fixer.Apply(ctx, change.Plugin, workdir, p.Target, change)
	if err != nil && resp.Schema == contract.SchemaPlugin && !resp.OK && resp.Error != "" {
		// the plugin answered and said no (the client reports that as an error too): a refusal, not a failure
		return port.PR{}, &Refusal{Proposal: p.ID, Track: p.Track, Reason: resp.Error}
	}
	if errors.Is(err, fixer.ErrNoChange) { // already applied (e.g. by a sibling incident's PR): terminal, not a failure
		return port.PR{}, &Refusal{Proposal: p.ID, Track: p.Track, NoOp: true, Reason: i18n.T("prop.no-change")}
	}
	if err != nil {
		return port.PR{}, fmt.Errorf("propose: apply %s: %w", p.ID, err)
	}
	if !resp.OK {
		return port.PR{}, &Refusal{Proposal: p.ID, Track: p.Track, Reason: resp.Error}
	}
	in.FixSummary = resp.Summary
	if o.ColdStart {
		in.ColdStart = true
		d, ok := o.Forge.(DraftOpener)
		if !ok { // checked before the fixer ran (Handle); a draft or nothing
			return port.PR{}, errors.New("propose: cold start: the forge cannot open draft PRs")
		}
		pr, err = d.OpenDraft(ctx, repo, Branch(p.ID), i18n.T("pr.coldstart.title")+Title(p), Body(p, in), workdir)
	} else {
		pr, err = o.Forge.Open(ctx, repo, Branch(p.ID), Title(p), Body(p, in), workdir)
	}
	if err != nil {
		return port.PR{}, fmt.Errorf("propose: open PR for %s: %w", p.ID, err)
	}
	return pr, nil
}
