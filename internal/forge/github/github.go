// Package github: port.Forge on GitHub through the gh CLI (and git for the working copy). Every
// external command goes through an injectable Runner, so tests use a fake and never reach GitHub.
// The repo id is "owner/name". PR ids are PR numbers.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// Runner runs a command in dir (stdin may be nil) and returns its stdout.
type Runner interface {
	Run(ctx context.Context, dir string, stdin []byte, name string, args ...string) ([]byte, error)
}

// ExecRunner runs real commands.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, dir string, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

// Forge implements port.Forge on GitHub.
type Forge struct {
	Run         Runner
	AuthorName  string
	AuthorEmail string
	TempDir     string // where checkouts go ("" = os.TempDir)
	// Trailer: appended to every commit message after a blank line (e.g. a Co-Authored-By line); "" = none.
	Trailer string
	// HTTPS: clone with git over https://github.com/<repo> instead of `gh repo clone` (which follows gh's
	// git_protocol, ssh on some hosts without a usable key); pushes then use git's https credentials.
	HTTPS bool
}

func (f *Forge) message(title string) string {
	if f.Trailer == "" {
		return title
	}
	return title + "\n\n" + f.Trailer
}

var _ port.Forge = (*Forge)(nil)

// New returns a Forge running the real gh / git.
func New() *Forge {
	return &Forge{Run: ExecRunner{}, AuthorName: "remedy-platform", AuthorEmail: "remedy-platform@users.noreply.github.com"}
}

var repoID = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func checkRepo(repo string) error {
	if !repoID.MatchString(repo) {
		return fmt.Errorf("github: repo id must be owner/name: %q", repo)
	}
	return nil
}

func (f *Forge) git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return f.Run.Run(ctx, dir, nil, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false"}, args...)...)
}

// Checkout clones the default branch (shallow) into a temp dir.
func (f *Forge) Checkout(ctx context.Context, repo string) (string, error) {
	if err := checkRepo(repo); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(f.TempDir, "remedy-gh-")
	if err != nil {
		return "", err
	}
	var err2 error
	if f.HTTPS {
		_, err2 = f.Run.Run(ctx, "", nil, "git", "clone", "--depth=1", "--quiet", "https://github.com/"+repo+".git", dir)
	} else {
		_, err2 = f.Run.Run(ctx, "", nil, "gh", "repo", "clone", repo, dir, "--", "--depth=1", "--quiet")
	}
	if err := err2; err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func (f *Forge) defaultBranch(ctx context.Context, repo string) (string, error) {
	out, err := f.Run.Run(ctx, "", nil, "gh", "repo", "view", repo, "--json", "defaultBranchRef", "--jq", ".defaultBranchRef.name")
	if err != nil {
		return "", err
	}
	b := strings.TrimSpace(string(out))
	if b == "" {
		return "", fmt.Errorf("github: %s: no default branch", repo)
	}
	return b, nil
}

// Open commits workdir's changes on branch, pushes it and creates the PR (body via stdin).
// When pushing succeeded but creating the PR failed, the remote branch is deleted again.
func (f *Forge) Open(ctx context.Context, repo, branch, title, body, workdir string) (port.PR, error) {
	return f.open(ctx, repo, branch, title, body, workdir, false)
}

// OpenDraft: Open as a draft PR (gh pr create --draft; propose.DraftOpener).
func (f *Forge) OpenDraft(ctx context.Context, repo, branch, title, body, workdir string) (port.PR, error) {
	return f.open(ctx, repo, branch, title, body, workdir, true)
}

func (f *Forge) open(ctx context.Context, repo, branch, title, body, workdir string, draft bool) (port.PR, error) {
	if err := checkRepo(repo); err != nil {
		return port.PR{}, err
	}
	if branch == "" || strings.HasPrefix(branch, "-") || strings.Contains(branch, "..") {
		return port.PR{}, fmt.Errorf("github: invalid branch %q", branch)
	}
	base, err := f.defaultBranch(ctx, repo)
	if err != nil {
		return port.PR{}, err
	}
	if err := f.commitPush(ctx, branch, title, workdir); err != nil {
		return port.PR{}, err
	}
	args := []string{"pr", "create", "--repo", repo, "--base", base, "--head", branch, "--title", title, "--body-file", "-"}
	if draft {
		args = append(args, "--draft")
	}
	out, err := f.Run.Run(ctx, workdir, []byte(body), "gh", args...)
	if err != nil {
		_, _ = f.git(context.WithoutCancel(ctx), workdir, "push", "--quiet", "origin", "--delete", branch)
		return port.PR{}, err
	}
	url := strings.TrimSpace(string(out))
	if i := strings.LastIndex(url, "\n"); i >= 0 {
		url = url[i+1:]
	}
	num := url[strings.LastIndex(url, "/")+1:]
	if _, err := strconv.Atoi(num); err != nil {
		return port.PR{}, fmt.Errorf("github: unexpected gh pr create output %q", out)
	}
	return port.PR{ID: num, URL: url, Repo: repo, Branch: branch, State: "open"}, nil
}

func (f *Forge) commitPush(ctx context.Context, branch, title, workdir string) error {
	steps := [][]string{
		{"checkout", "--quiet", "-B", branch},
		{"add", "-A"},
		{"-c", "user.name=" + f.AuthorName, "-c", "user.email=" + f.AuthorEmail, "commit", "--quiet", "-m", f.message(title)},
		{"push", "--quiet", "--force", "origin", "HEAD:refs/heads/" + branch},
	}
	for _, s := range steps {
		if _, err := f.git(ctx, workdir, s...); err != nil {
			return err
		}
	}
	return nil
}

// Push replaces the platform's own PR branch with workdir's changes on top of the default branch (a checkout
// from Checkout), like Open does before it creates the PR. The open PR follows the branch.
func (f *Forge) Push(ctx context.Context, repo, branch, title, workdir string) error {
	if err := checkRepo(repo); err != nil {
		return err
	}
	if !strings.HasPrefix(branch, "remedy/") || strings.Contains(branch, "..") {
		return fmt.Errorf("github: push only to the platform's own remedy/ branches, not %q", branch)
	}
	return f.commitPush(ctx, branch, title, workdir)
}

var safePath = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_./-]*$`)

// ReadFile returns path on ref (a branch) of repo; (nil, nil) when it does not exist there.
func (f *Forge) ReadFile(ctx context.Context, repo, ref, path string) ([]byte, error) {
	if err := checkRepo(repo); err != nil {
		return nil, err
	}
	if !safePath.MatchString(path) || strings.Contains(path, "..") || !safePath.MatchString(ref) {
		return nil, fmt.Errorf("github: bad path / ref %q %q", path, ref)
	}
	out, err := f.Run.Run(ctx, "", nil, "gh", "api", "-H", "Accept: application/vnd.github.raw",
		"repos/"+repo+"/contents/"+path+"?ref="+ref)
	if err != nil {
		if strings.Contains(err.Error(), "404") || strings.Contains(err.Error(), "Not Found") {
			return nil, nil
		}
		return nil, err
	}
	return out, nil
}

type ghComment struct {
	Body string `json:"body"`
}

type ghPR struct {
	Number      int         `json:"number"`
	URL         string      `json:"url"`
	State       string      `json:"state"` // OPEN | MERGED | CLOSED
	HeadRefName string      `json:"headRefName"`
	MergedAt    *time.Time  `json:"mergedAt"`
	ClosedAt    *time.Time  `json:"closedAt"`
	Comments    []ghComment `json:"comments"`
}

const prFields = "number,url,state,headRefName,mergedAt,closedAt,comments"

func (p ghPR) toPR(repo string) port.PR {
	pr := port.PR{ID: strconv.Itoa(p.Number), URL: p.URL, Repo: repo, Branch: p.HeadRefName, State: strings.ToLower(p.State)}
	if p.MergedAt != nil && !p.MergedAt.IsZero() {
		t := p.MergedAt.UTC()
		pr.MergedAt = &t
	}
	if p.ClosedAt != nil && !p.ClosedAt.IsZero() {
		t := p.ClosedAt.UTC()
		pr.ClosedAt = &t
	}
	if pr.State == "closed" && len(p.Comments) > 0 { // the closing comment, by convention the last one
		pr.Reason = p.Comments[len(p.Comments)-1].Body
	}
	return pr
}

// Get returns PR number id.
func (f *Forge) Get(ctx context.Context, repo, id string) (port.PR, error) {
	if err := checkRepo(repo); err != nil {
		return port.PR{}, err
	}
	if _, err := strconv.Atoi(id); err != nil {
		return port.PR{}, fmt.Errorf("github: PR id must be a number: %q", id)
	}
	out, err := f.Run.Run(ctx, "", nil, "gh", "pr", "view", id, "--repo", repo, "--json", prFields)
	if err != nil {
		return port.PR{}, err
	}
	var p ghPR
	if err := json.Unmarshal(out, &p); err != nil {
		return port.PR{}, fmt.Errorf("github: gh pr view: %w", err)
	}
	return p.toPR(repo), nil
}

// FindByBranch returns the open PR on branch, else the most recent one, else nil.
func (f *Forge) FindByBranch(ctx context.Context, repo, branch string) (*port.PR, error) {
	if err := checkRepo(repo); err != nil {
		return nil, err
	}
	out, err := f.Run.Run(ctx, "", nil, "gh", "pr", "list", "--repo", repo, "--head", branch, "--state", "all",
		"--json", prFields, "--limit", "20")
	if err != nil {
		return nil, err
	}
	var ps []ghPR
	if err := json.Unmarshal(out, &ps); err != nil {
		return nil, fmt.Errorf("github: gh pr list: %w", err)
	}
	var best *ghPR
	for i := range ps {
		p := &ps[i]
		if p.HeadRefName != branch {
			continue
		}
		if p.State == "OPEN" {
			pr := p.toPR(repo)
			return &pr, nil
		}
		if best == nil || p.Number > best.Number {
			best = p
		}
	}
	if best == nil {
		return nil, nil
	}
	pr := best.toPR(repo)
	return &pr, nil
}

// Comment adds a comment to PR id (body via stdin).
func (f *Forge) Comment(ctx context.Context, repo, id, body string) error {
	if err := checkRepo(repo); err != nil {
		return err
	}
	if _, err := strconv.Atoi(id); err != nil {
		return errors.New("github: PR id must be a number")
	}
	_, err := f.Run.Run(ctx, "", []byte(body), "gh", "pr", "comment", id, "--repo", repo, "--body-file", "-")
	return err
}
