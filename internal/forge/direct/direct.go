// Package direct: the forge side of a change applied directly to the running system (the live ops, design §6.40):
// there is no repository and no pull request, but the loop still tracks a change by its PR (merged → live → verified;
// the repeat-fix limit and the rate limit count PRs). A direct change gets a PR record that is merged at the moment it
// was applied, under a pseudo repository "live:<namespace>"; Forge answers for those repositories and passes every
// other one to the real forge.
package direct

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// Prefix of the pseudo repositories.
const Prefix = "live:"

// Repo: the pseudo repository of direct changes in a namespace.
func Repo(namespace string) string { return Prefix + namespace }

// IsRepo: repo is a pseudo repository of direct changes.
func IsRepo(repo string) bool { return strings.HasPrefix(repo, Prefix) }

// Applied: the PR record of a change applied at at (merged then; the id keeps the time, so Get needs no state).
func Applied(repo, branch string, at time.Time) port.PR {
	at = at.UTC().Truncate(time.Second)
	id := branch + "@" + strconv.FormatInt(at.Unix(), 10)
	return port.PR{ID: id, URL: repo + "#" + id, Repo: repo, Branch: branch, State: "merged", MergedAt: &at}
}

// Forge: the real forge, plus the pseudo repositories.
type Forge struct{ Inner port.Forge }

var errNoRepo = errors.New("direct: a change applied directly has no repository")

func (f Forge) Open(ctx context.Context, repo, branch, title, body, workdir string) (port.PR, error) {
	if IsRepo(repo) {
		return port.PR{}, errNoRepo
	}
	return f.Inner.Open(ctx, repo, branch, title, body, workdir)
}

// OpenDraft: the real forge's drafts (propose.DraftOpener).
func (f Forge) OpenDraft(ctx context.Context, repo, branch, title, body, workdir string) (port.PR, error) {
	d, ok := f.Inner.(interface {
		OpenDraft(ctx context.Context, repo, branch, title, body, workdir string) (port.PR, error)
	})
	if IsRepo(repo) || !ok {
		return port.PR{}, fmt.Errorf("forge for %s cannot open draft PRs", repo)
	}
	return d.OpenDraft(ctx, repo, branch, title, body, workdir)
}

func (f Forge) Get(ctx context.Context, repo, id string) (port.PR, error) {
	if !IsRepo(repo) {
		return f.Inner.Get(ctx, repo, id)
	}
	i := strings.LastIndex(id, "@")
	sec, err := strconv.ParseInt(id[i+1:], 10, 64)
	if i < 0 || err != nil {
		return port.PR{}, fmt.Errorf("direct: not the id of a direct change: %q", id)
	}
	return Applied(repo, id[:i], time.Unix(sec, 0)), nil
}

func (f Forge) FindByBranch(ctx context.Context, repo, branch string) (*port.PR, error) {
	if IsRepo(repo) {
		return nil, nil // applied at once: never open
	}
	return f.Inner.FindByBranch(ctx, repo, branch)
}

func (f Forge) Comment(ctx context.Context, repo, id, body string) error {
	if IsRepo(repo) {
		return nil
	}
	return f.Inner.Comment(ctx, repo, id, body)
}

func (f Forge) Checkout(ctx context.Context, repo string) (string, error) {
	if IsRepo(repo) {
		return "", errNoRepo
	}
	return f.Inner.Checkout(ctx, repo)
}
