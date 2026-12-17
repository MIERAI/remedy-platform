// Package localgit: a port.Forge over local git repositories (tests, e2e, M1 lab).
//
// The repo id is the repository's absolute path. A "PR" is a branch plus a metadata JSON file at
// <git-common-dir>/remedy-prs/<branch>.json holding title, body, comments and state. A PR counts as
// merged when its head commit is an ancestor of the default branch (or the metadata says so), and as
// closed when the metadata says so (or when it says open but the branch no longer exists in the repo: a reset or a
// deleted branch left the metadata behind, see PruneStale). Admin helpers (Merge, Close, Edit, List) simulate the human side.
package localgit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// Forge implements port.Forge for local repositories.
type Forge struct {
	// AuthorName / AuthorEmail: identity of the commits the platform makes.
	AuthorName  string
	AuthorEmail string
	// Now: clock (tests). Nil = time.Now.
	Now func() time.Time
}

// New returns a Forge with the default platform identity.
func New() *Forge {
	return &Forge{AuthorName: "remedy-platform", AuthorEmail: "remedy-platform@localhost"}
}

var _ port.Forge = (*Forge)(nil)

// Comment: one comment on a local PR.
type Comment struct {
	Body string    `json:"body"`
	At   time.Time `json:"at"`
}

// Meta: the metadata file of a local PR.
type Meta struct {
	Branch    string     `json:"branch"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	Head      string     `json:"head"` // commit sha of the proposal commit
	Base      string     `json:"base"` // default branch at open time
	State     string     `json:"state"`
	CreatedAt time.Time  `json:"created_at"`
	MergedAt  *time.Time `json:"merged_at,omitempty"`
	ClosedAt  *time.Time `json:"closed_at,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	// Draft: opened as a draft (OpenDraft: the accuracy gate's cold-start PRs). A local draft is merged like any PR —
	// by a human (or the zoo runner playing one); nothing here merges on its own.
	Draft    bool      `json:"draft,omitempty"`
	Comments []Comment `json:"comments,omitempty"`
	// History: earlier PRs on the same branch (closed or merged) that a new Open replaced.
	History []Meta `json:"history,omitempty"`
}

func (f *Forge) now() time.Time {
	if f.Now != nil {
		return f.Now().UTC()
	}
	return time.Now().UTC()
}

// git runs git with hooks and signing disabled; returns trimmed stdout.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false", "-c", "init.defaultBranch=main"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func checkRepo(repo string) error {
	if !filepath.IsAbs(repo) {
		return fmt.Errorf("localgit: repo id must be an absolute path: %q", repo)
	}
	return nil
}

func validBranch(branch string) error {
	if branch == "" || strings.Contains(branch, "..") || strings.HasPrefix(branch, "/") || strings.HasPrefix(branch, "-") {
		return fmt.Errorf("localgit: invalid branch %q", branch)
	}
	return nil
}

// DefaultBranch: main, else master, else the checked-out branch.
func DefaultBranch(ctx context.Context, repo string) (string, error) {
	for _, b := range []string{"main", "master"} {
		if _, err := git(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+b); err == nil {
			return b, nil
		}
	}
	return git(ctx, repo, "symbolic-ref", "--short", "HEAD")
}

func metaPath(ctx context.Context, repo, branch string) (string, error) {
	gd, err := git(ctx, repo, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(gd) {
		gd = filepath.Join(repo, gd)
	}
	return filepath.Join(gd, "remedy-prs", filepath.FromSlash(branch)+".json"), nil
}

func readMeta(ctx context.Context, repo, branch string) (*Meta, error) {
	p, err := metaPath(ctx, repo, branch)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m Meta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("localgit: %s: %w", p, err)
	}
	return &m, nil
}

func writeMeta(ctx context.Context, repo string, m *Meta) error {
	p, err := metaPath(ctx, repo, m.Branch)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p) // atomic replace
}

// Checkout clones the repo's default branch into a fresh temp dir.
func (f *Forge) Checkout(ctx context.Context, repo string) (string, error) {
	if err := checkRepo(repo); err != nil {
		return "", err
	}
	def, err := DefaultBranch(ctx, repo)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "remedy-checkout-")
	if err != nil {
		return "", err
	}
	if _, err := git(ctx, "", "clone", "--quiet", "--no-local", "--branch", def, repo, dir); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// Open commits the working-tree changes in workdir on a new branch, pushes the branch to repo and
// writes the PR metadata. On failure nothing is left in repo (the branch is removed again).
func (f *Forge) Open(ctx context.Context, repo, branch, title, body, workdir string) (port.PR, error) {
	return f.open(ctx, repo, branch, title, body, workdir, false)
}

// OpenDraft: Open, marked as a draft in the PR metadata (propose.DraftOpener).
func (f *Forge) OpenDraft(ctx context.Context, repo, branch, title, body, workdir string) (port.PR, error) {
	return f.open(ctx, repo, branch, title, body, workdir, true)
}

func (f *Forge) open(ctx context.Context, repo, branch, title, body, workdir string, draft bool) (port.PR, error) {
	if err := checkRepo(repo); err != nil {
		return port.PR{}, err
	}
	if err := validBranch(branch); err != nil {
		return port.PR{}, err
	}
	prev, err := readMeta(ctx, repo, branch)
	if err != nil {
		return port.PR{}, err
	}
	if prev != nil {
		if pr, err := f.Get(ctx, repo, branch); err == nil && pr.State == "open" {
			return port.PR{}, fmt.Errorf("localgit: an open PR already exists on %s", branch)
		}
	}
	def, err := DefaultBranch(ctx, repo)
	if err != nil {
		return port.PR{}, err
	}
	if _, err := git(ctx, workdir, "checkout", "--quiet", "-B", branch); err != nil {
		return port.PR{}, err
	}
	if _, err := git(ctx, workdir, "add", "-A"); err != nil {
		return port.PR{}, err
	}
	if st, err := git(ctx, workdir, "status", "--porcelain"); err != nil {
		return port.PR{}, err
	} else if st == "" {
		return port.PR{}, errors.New("localgit: nothing to commit in workdir")
	}
	if _, err := git(ctx, workdir, "-c", "user.name="+f.AuthorName, "-c", "user.email="+f.AuthorEmail,
		"commit", "--quiet", "-m", title); err != nil {
		return port.PR{}, err
	}
	head, err := git(ctx, workdir, "rev-parse", "HEAD")
	if err != nil {
		return port.PR{}, err
	}
	// Force: a branch left over from an earlier closed / merged PR on the same id is replaced.
	if _, err := git(ctx, workdir, "push", "--quiet", "--force", repo, "HEAD:refs/heads/"+branch); err != nil {
		return port.PR{}, err
	}
	m := &Meta{Branch: branch, Title: title, Body: body, Head: head, Base: def, State: "open", CreatedAt: f.now(), Draft: draft}
	if prev != nil {
		m.History = append(prev.History, *prev)
		m.History[len(m.History)-1].History = nil
	}
	if err := writeMeta(ctx, repo, m); err != nil {
		_, _ = git(context.WithoutCancel(ctx), repo, "branch", "-D", branch)
		return port.PR{}, err
	}
	return f.toPR(ctx, repo, m)
}

func (f *Forge) toPR(ctx context.Context, repo string, m *Meta) (port.PR, error) {
	pr := port.PR{ID: m.Branch, URL: "file://" + repo + "#" + m.Branch, Repo: repo, Branch: m.Branch, State: m.State,
		MergedAt: m.MergedAt, ClosedAt: m.ClosedAt, Reason: m.Reason}
	if pr.State == "open" {
		merged, at, err := mergedInto(ctx, repo, m)
		if err != nil {
			return port.PR{}, err
		}
		if merged {
			pr.State, pr.MergedAt = "merged", at
		}
	}
	if pr.State == "open" && !branchExists(ctx, repo, m.Branch) {
		// the metadata says open, the branch is gone (the repo was reset / the branch deleted): nothing can be merged
		// or commented on any more, and a proposal on this branch must not be deduplicated against it
		pr.State, pr.Reason = "closed", fmt.Sprintf("branch %s no longer exists in the repository (stale PR metadata)", m.Branch)
		slog.Warn("localgit: PR metadata points at a branch that no longer exists; treating the PR as closed", "repo", repo, "branch", m.Branch)
	}
	if pr.State == "closed" && pr.Reason == "" && len(m.Comments) > 0 {
		pr.Reason = m.Comments[len(m.Comments)-1].Body
	}
	return pr, nil
}

// branchExists: refs/heads/<branch> exists in repo.
func branchExists(ctx context.Context, repo, branch string) bool {
	_, err := git(ctx, repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

// PruneStale removes the PR metadata whose branch no longer exists in repo (a reset to an earlier commit that also
// deleted the remedy/* branches leaves it behind). Metadata of PRs whose branch exists is never touched, and nothing
// else is: a second call finds nothing. Returns the branches whose metadata was removed, sorted.
func PruneStale(ctx context.Context, repo string) ([]string, error) {
	if err := checkRepo(repo); err != nil {
		return nil, err
	}
	p, err := metaPath(ctx, repo, "x")
	if err != nil {
		return nil, err
	}
	root := filepath.Dir(p)
	var removed []string
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return filepath.SkipDir
		}
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".json") {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		branch := strings.TrimSuffix(filepath.ToSlash(rel), ".json")
		if branchExists(ctx, repo, branch) {
			return nil
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		removed = append(removed, branch)
		return nil
	})
	sort.Strings(removed)
	return removed, err
}

// mergedInto: the PR head is an ancestor of the default branch (merged by plain git, outside Merge).
func mergedInto(ctx context.Context, repo string, m *Meta) (bool, *time.Time, error) {
	if m.Head == "" {
		return false, nil, nil
	}
	def, err := DefaultBranch(ctx, repo)
	if err != nil {
		return false, nil, err
	}
	if _, err := git(ctx, repo, "merge-base", "--is-ancestor", m.Head, def); err != nil {
		return false, nil, nil // not an ancestor (or unknown commit)
	}
	// The earliest commit on the default branch that contains head = the merge.
	out, err := git(ctx, repo, "log", "--ancestry-path", "--format=%cI", m.Head+".."+def)
	if err != nil || out == "" {
		return true, nil, nil
	}
	lines := strings.Split(out, "\n")
	t, err := time.Parse(time.RFC3339, lines[len(lines)-1])
	if err != nil {
		return true, nil, nil
	}
	t = t.UTC()
	return true, &t, nil
}

// Get returns the PR whose id is the branch name.
func (f *Forge) Get(ctx context.Context, repo, id string) (port.PR, error) {
	if err := checkRepo(repo); err != nil {
		return port.PR{}, err
	}
	m, err := readMeta(ctx, repo, id)
	if err != nil {
		return port.PR{}, err
	}
	if m == nil {
		return port.PR{}, fmt.Errorf("localgit: no PR %s in %s", id, repo)
	}
	return f.toPR(ctx, repo, m)
}

// FindByBranch returns the PR on branch (any state), or nil.
func (f *Forge) FindByBranch(ctx context.Context, repo, branch string) (*port.PR, error) {
	if err := checkRepo(repo); err != nil {
		return nil, err
	}
	m, err := readMeta(ctx, repo, branch)
	if err != nil || m == nil {
		return nil, err
	}
	pr, err := f.toPR(ctx, repo, m)
	if err != nil {
		return nil, err
	}
	return &pr, nil
}

// Comment appends a comment to the PR's metadata.
func (f *Forge) Comment(ctx context.Context, repo, id, body string) error {
	m, err := readMeta(ctx, repo, id)
	if err != nil {
		return err
	}
	if m == nil {
		return fmt.Errorf("localgit: no PR %s in %s", id, repo)
	}
	m.Comments = append(m.Comments, Comment{Body: body, At: f.now()})
	return writeMeta(ctx, repo, m)
}

// ---- admin helpers: the human side (tests, e2e, `remedy pr`) ----

// Show returns the full metadata of a PR (with the computed state).
func (f *Forge) Show(ctx context.Context, repo, branch string) (*Meta, error) {
	m, err := readMeta(ctx, repo, branch)
	if err != nil || m == nil {
		if m == nil && err == nil {
			err = fmt.Errorf("localgit: no PR %s in %s", branch, repo)
		}
		return nil, err
	}
	pr, err := f.toPR(ctx, repo, m)
	if err != nil {
		return nil, err
	}
	m.State, m.MergedAt = pr.State, pr.MergedAt
	return m, nil
}

// List returns every PR of a repo, newest first.
func (f *Forge) List(ctx context.Context, repo string) ([]port.PR, error) {
	if err := checkRepo(repo); err != nil {
		return nil, err
	}
	p, err := metaPath(ctx, repo, "x")
	if err != nil {
		return nil, err
	}
	root := filepath.Dir(p)
	type item struct {
		pr port.PR
		at time.Time
	}
	var items []item
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return filepath.SkipDir
		}
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".json") {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		m, err := readMeta(ctx, repo, strings.TrimSuffix(filepath.ToSlash(rel), ".json"))
		if err != nil || m == nil {
			return err
		}
		pr, err := f.toPR(ctx, repo, m)
		if err != nil {
			return err
		}
		items = append(items, item{pr, m.CreatedAt})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].at.After(items[j].at) })
	out := make([]port.PR, len(items))
	for i, it := range items {
		out[i] = it.pr
	}
	return out, nil
}

// Merge merges the PR branch into the default branch with --no-ff (in repo itself: the default branch
// must be checked out and clean) and marks the PR merged.
func (f *Forge) Merge(ctx context.Context, repo, branch string) error {
	m, err := readMeta(ctx, repo, branch)
	if err != nil {
		return err
	}
	if m == nil {
		return fmt.Errorf("localgit: no PR %s in %s", branch, repo)
	}
	if m.State != "open" {
		return fmt.Errorf("localgit: PR %s is %s", branch, m.State)
	}
	def, err := DefaultBranch(ctx, repo)
	if err != nil {
		return err
	}
	cur, err := git(ctx, repo, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return err
	}
	if cur != def {
		return fmt.Errorf("localgit: %s has %s checked out, not the default branch %s", repo, cur, def)
	}
	if _, err := git(ctx, repo, "-c", "user.name="+f.AuthorName, "-c", "user.email="+f.AuthorEmail,
		"merge", "--quiet", "--no-ff", "--no-edit", "-m", "Merge "+branch+": "+m.Title, branch); err != nil {
		_, _ = git(context.WithoutCancel(ctx), repo, "merge", "--abort")
		return err
	}
	// The head may have moved (a human edited the branch): record the merged tip.
	if tip, err := git(ctx, repo, "rev-parse", branch); err == nil {
		m.Head = tip
	}
	now := f.now()
	m.State, m.MergedAt = "merged", &now
	return writeMeta(ctx, repo, m)
}

// Close marks the PR closed with a reason (a rejection).
func (f *Forge) Close(ctx context.Context, repo, branch, reason string) error {
	m, err := readMeta(ctx, repo, branch)
	if err != nil {
		return err
	}
	if m == nil {
		return fmt.Errorf("localgit: no PR %s in %s", branch, repo)
	}
	if m.State != "open" {
		return fmt.Errorf("localgit: PR %s is %s", branch, m.State)
	}
	now := f.now()
	m.State, m.ClosedAt, m.Reason = "closed", &now, reason
	if reason != "" {
		m.Comments = append(m.Comments, Comment{Body: reason, At: now})
	}
	return writeMeta(ctx, repo, m)
}

// Edit commits a new content of one file on the PR branch (a human filling `待确认` before merging).
// The repo's own working tree is not touched.
func (f *Forge) Edit(ctx context.Context, repo, branch, file, content string) error {
	return f.EditWith(ctx, repo, branch, file, content, "review: edit "+file)
}

func checkRelFile(file string) error {
	if file == "" || filepath.IsAbs(file) || strings.HasPrefix(filepath.Clean(file), "..") {
		return fmt.Errorf("localgit: file must be relative to the repo: %q", file)
	}
	return nil
}

// EditWith is Edit with a commit message.
func (f *Forge) EditWith(ctx context.Context, repo, branch, file, content, message string) error {
	m, err := readMeta(ctx, repo, branch)
	if err != nil {
		return err
	}
	if m == nil {
		return fmt.Errorf("localgit: no PR %s in %s", branch, repo)
	}
	if err := checkRelFile(file); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "remedy-edit-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if _, err := git(ctx, "", "clone", "--quiet", "--no-local", "--branch", branch, repo, dir); err != nil {
		return err
	}
	p := filepath.Join(dir, file)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		return err
	}
	if _, err := git(ctx, dir, "add", "--", file); err != nil {
		return err
	}
	if _, err := git(ctx, dir, "-c", "user.name=reviewer", "-c", "user.email=reviewer@localhost",
		"commit", "--quiet", "-m", message); err != nil {
		return err
	}
	if _, err := git(ctx, dir, "push", "--quiet", "origin", "HEAD:refs/heads/"+branch); err != nil {
		return err
	}
	tip, err := git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	m.Head = tip
	return writeMeta(ctx, repo, m)
}

// CommitDefault commits a new content of one file directly on the default branch, in repo itself (like
// Merge: the default branch must be checked out and clean). A human action (`remedy label`), never
// the loop's.
func (f *Forge) CommitDefault(ctx context.Context, repo, file, content, message string) error {
	if err := checkRepo(repo); err != nil {
		return err
	}
	if err := checkRelFile(file); err != nil {
		return err
	}
	def, err := DefaultBranch(ctx, repo)
	if err != nil {
		return err
	}
	cur, err := git(ctx, repo, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return err
	}
	if cur != def {
		return fmt.Errorf("localgit: %s has %s checked out, not the default branch %s", repo, cur, def)
	}
	if st, err := git(ctx, repo, "status", "--porcelain"); err != nil {
		return err
	} else if st != "" {
		return fmt.Errorf("localgit: %s has uncommitted changes", repo)
	}
	p := filepath.Join(repo, file)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		return err
	}
	if _, err := git(ctx, repo, "add", "--", file); err != nil {
		return err
	}
	if st, err := git(ctx, repo, "status", "--porcelain"); err != nil || st == "" {
		return err // nothing changed
	}
	if _, err := git(ctx, repo, "-c", "user.name=reviewer", "-c", "user.email=reviewer@localhost",
		"commit", "--quiet", "-m", message); err != nil {
		_, _ = git(context.WithoutCancel(ctx), repo, "reset", "--quiet", "--", file)
		_, _ = git(context.WithoutCancel(ctx), repo, "checkout", "--quiet", "--", file)
		return err
	}
	return nil
}
