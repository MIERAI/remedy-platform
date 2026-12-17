package propose

import (
	"context"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// The proposer's part of the accuracy gate's cold start (gate.cold_start, design §5 "冷启动"): a root fix the cold
// start let through becomes a PR only as a low-trust draft, only for a revert of the platform-found repository commit,
// with no field left to a human, on the incident's first try, and at most MaxColdStartPerDay per repository. The
// platform never merges it (no forge here can merge).

// ColdStartOp: the one change a cold-start PR may make (decided 2026-12-17).
const ColdStartOp = "gitops/revert-change"

// MaxColdStartPerDay: cold-start PRs per target repo in 24 hours.
const MaxColdStartPerDay = 1

// DraftOpener: a forge that opens draft PRs (localgit, github; server.RepoForge routes it).
type DraftOpener interface {
	OpenDraft(ctx context.Context, repo, branch, title, body, workdir string) (port.PR, error)
}

// ColdStartRefused: why the proposal cannot be a cold-start PR ("" = it can, so far): not a revert-change, a field
// left to a human, an earlier try on the incident, or a forge that cannot open drafts.
func ColdStartRefused(p contract.Proposal, previous []string, f port.Forge) string {
	switch {
	case p.Change.Plugin+"/"+p.Change.Op != ColdStartOp:
		return i18n.T("prop.coldstart-op", p.Change.Plugin+"/"+p.Change.Op)
	case len(p.Change.NeedsHuman) > 0 || len(p.NeedsHuman) > 0:
		return i18n.T("prop.coldstart-human")
	case len(previous) > 0:
		return i18n.T("prop.coldstart-tried")
	}
	if _, ok := f.(DraftOpener); !ok {
		return i18n.T("prop.coldstart-no-draft")
	}
	return ""
}

// ColdStartPRsSince: cold-start PRs opened for repo since t (incidents whose diagnosis is of the cold-start tier and
// that have a PR proposed at or after t).
func ColdStartPRsSince(ctx context.Context, st port.Store, repo string, since time.Time) (int, error) {
	incs, err := st.ListByState(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, inc := range incs {
		d, p := inc.Diagnosis, inc.Proposal
		if d == nil || d.GateTier != contract.GateTierColdStart || inc.PR == nil || p == nil {
			continue
		}
		if p.Target.Repo == repo && !p.At.Before(since) {
			n++
		}
	}
	return n, nil
}
