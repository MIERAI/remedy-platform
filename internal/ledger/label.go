package ledger

// Human labels (design §5, §7.2): outcomes reach the accuracy gate only from the default branch, and
// only with human: correct | incorrect. Entries lists every outcome — merged ones and those still on
// an open ledger PR — and Label brings one onto the default branch with the human's label.
//
// Merging is a human action: Label merges only through a forge that implements Admin (localgit, run
// by the human from the CLI). On any other forge (GitHub) it stops with ErrNeedsMerge and the PR link.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Human labels.
const (
	HumanCorrect   = "correct"
	HumanIncorrect = "incorrect"
	HumanUnknown   = "unknown"
)

// Entry: one outcome file in the ledger, merged or on an open ledger PR.
type Entry struct {
	Outcome contract.Outcome
	Path    string   // file in the data repo
	Branch  string   // ledger branch; "" = only on the default branch
	PR      *port.PR // the open ledger PR (nil when merged)
}

// Merged: the outcome is on the default branch (the gate sees it).
func (e Entry) Merged() bool { return e.PR == nil }

// Pending: waiting for a human — unmerged, or merged without a correct / incorrect label.
func (e Entry) Pending() bool {
	return !e.Merged() || (e.Outcome.Human != HumanCorrect && e.Outcome.Human != HumanIncorrect)
}

// Admin: forges whose PRs the CLI may merge on a human's explicit command (localgit).
type Admin interface {
	// EditWith commits new content of one file on a PR branch with the given message.
	EditWith(ctx context.Context, repo, branch, file, content, message string) error
	Merge(ctx context.Context, repo, branch string) error
	// CommitDefault commits new content of one file on the default branch.
	CommitDefault(ctx context.Context, repo, file, content, message string) error
}

// ErrNeedsMerge: the outcome is on a PR that a human must merge on the forge.
var ErrNeedsMerge = errors.New("ledger: the ledger PR must be merged by a human on the forge")

const branchPrefix = "remedy/ledger-"

func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// incidentOf: the ledger key in a ledger branch name (remedy/ledger-<incident>[.mitigation]-<state>).
func incidentOf(branch string) string {
	s := strings.TrimPrefix(branch, branchPrefix)
	states := []string{contract.OutcomeNotEffective, contract.OutcomeReportOnly, contract.OutcomeNoFix,
		contract.OutcomeResolved, contract.OutcomeMitigated, contract.OutcomeRejected, contract.OutcomeRegressed}
	for _, st := range states {
		if strings.HasSuffix(s, "-"+st) {
			return strings.TrimSuffix(s, "-"+st)
		}
	}
	return ""
}

// Entries returns every outcome: merged ones (default branch) and those on open ledger PRs, newest
// first. Closed ledger PRs (a human rejected the record) are left out.
func (l *Ledger) Entries(ctx context.Context) ([]Entry, error) {
	wd, err := l.Forge.Checkout(ctx, l.Repo)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(wd)
	var out []Entry
	files, err := gitOut(ctx, wd, "ls-tree", "-r", "--name-only", "HEAD", "--", "outcomes")
	if err != nil {
		return nil, err
	}
	for _, f := range strings.Fields(files) {
		if !strings.HasSuffix(f, ".json") {
			continue
		}
		o, err := readOutcome(ctx, wd, "HEAD", f)
		if err != nil {
			return nil, err
		}
		out = append(out, Entry{Outcome: o, Path: f})
	}
	// Ledger branches: fetched explicitly (the checkout may be shallow / single-branch).
	fetch := []string{"fetch", "--quiet"}
	if sh, _ := gitOut(ctx, wd, "rev-parse", "--is-shallow-repository"); strings.TrimSpace(sh) == "true" {
		fetch = append(fetch, "--depth=1")
	}
	fetch = append(fetch, "origin", "+refs/heads/"+branchPrefix+"*:refs/remotes/origin/"+branchPrefix+"*")
	if _, err := gitOut(ctx, wd, fetch...); err != nil {
		return nil, err
	}
	refs, err := gitOut(ctx, wd, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/remedy/") // patterns match whole path components
	if err != nil {
		return nil, err
	}
	for _, ref := range strings.Fields(refs) {
		branch := strings.TrimPrefix(ref, "refs/remotes/origin/")
		if !strings.HasPrefix(branch, branchPrefix) {
			continue
		}
		inc := incidentOf(branch)
		if inc == "" {
			continue
		}
		pr, err := l.Forge.FindByBranch(ctx, l.Repo, branch)
		if err != nil {
			return nil, err
		}
		if pr == nil || pr.State != "open" {
			continue // merged (already read from the default branch) or closed
		}
		bf, err := gitOut(ctx, wd, "ls-tree", "-r", "--name-only", ref, "--", "outcomes")
		if err != nil {
			return nil, err
		}
		for _, f := range strings.Fields(bf) {
			if path.Base(f) != inc+".json" {
				continue
			}
			o, err := readOutcome(ctx, wd, ref, f)
			if err != nil {
				return nil, err
			}
			out = append(out, Entry{Outcome: o, Path: f, Branch: branch, PR: pr})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Outcome.At.Equal(out[j].Outcome.At) {
			return out[i].Outcome.At.After(out[j].Outcome.At)
		}
		if out[i].Outcome.LedgerKey() != out[j].Outcome.LedgerKey() {
			return out[i].Outcome.LedgerKey() > out[j].Outcome.LedgerKey()
		}
		return !out[i].Merged() && out[j].Merged()
	})
	return out, nil
}

func readOutcome(ctx context.Context, wd, ref, file string) (contract.Outcome, error) {
	b, err := gitOut(ctx, wd, "show", ref+":"+file)
	if err != nil {
		return contract.Outcome{}, err
	}
	var o contract.Outcome
	if err := json.Unmarshal([]byte(b), &o); err != nil {
		return contract.Outcome{}, fmt.Errorf("ledger: %s:%s: %w", ref, file, err)
	}
	return o, nil
}

// Find returns the entry of an incident (its ledger key: <incident>, or <incident>.mitigation for the
// mitigation track) that a label applies to: the newest open ledger PR if there is
// one (it would replace the merged file), else the merged outcome. ok = false for an unknown incident.
func Find(entries []Entry, incident string) (Entry, bool) {
	var merged *Entry
	for i, e := range entries {
		if e.Outcome.LedgerKey() != incident {
			continue
		}
		if !e.Merged() {
			return e, true // entries are newest first
		}
		if merged == nil {
			merged = &entries[i]
		}
	}
	if merged != nil {
		return *merged, true
	}
	return Entry{}, false
}

// LabelInput: what the human says about one diagnosis.
type LabelInput struct {
	Human  string // correct | incorrect | unknown
	Note   string // optional; "" keeps the current note
	Actual string // optional: the real category; "" keeps the current one
}

// LabelResult: what Label did.
type LabelResult struct {
	Entry   Entry // the outcome as it is now
	Changed bool  // false = it was already like this on the default branch
	Merged  bool  // a ledger PR was merged
}

// Label sets the human label of an incident's outcome and brings it onto the default branch.
func (l *Ledger) Label(ctx context.Context, incident string, in LabelInput) (LabelResult, error) {
	switch in.Human {
	case HumanCorrect, HumanIncorrect, HumanUnknown:
	default:
		return LabelResult{}, fmt.Errorf("ledger: label %q (want correct | incorrect | unknown)", in.Human)
	}
	if in.Actual != "" {
		if err := checkName("category", in.Actual); err != nil {
			return LabelResult{}, err
		}
	}
	entries, err := l.Entries(ctx)
	if err != nil {
		return LabelResult{}, err
	}
	e, ok := Find(entries, incident)
	if !ok {
		return LabelResult{}, fmt.Errorf("ledger: no outcome for incident %q", incident)
	}
	o := e.Outcome
	o.Human = in.Human
	if in.Note != "" {
		o.HumanNote = in.Note
	}
	if in.Actual != "" {
		o.Actual = in.Actual
	}
	if o.Human == HumanCorrect && o.Actual != "" && o.Actual != o.Category {
		return LabelResult{}, fmt.Errorf("ledger: correct, but actual category %s differs from the diagnosed %s", o.Actual, o.Category)
	}
	content, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return LabelResult{}, err
	}
	content = append(content, '\n')
	changed := !sameOutcome(e.Outcome, o)
	msg := fmt.Sprintf("label: %s %s", incident, in.Human)
	if e.Merged() && !changed {
		return LabelResult{Entry: e, Changed: false}, nil
	}
	admin, ok := l.Forge.(Admin)
	if !ok {
		if !e.Merged() {
			return LabelResult{Entry: e}, fmt.Errorf("%w: %s", ErrNeedsMerge, prRef(e.PR))
		}
		return LabelResult{Entry: e}, fmt.Errorf("ledger: this forge cannot commit labels; edit %s on the default branch through a PR", e.Path)
	}
	res := LabelResult{Changed: changed}
	if e.Merged() {
		if err := admin.CommitDefault(ctx, l.Repo, e.Path, string(content), msg); err != nil {
			return LabelResult{}, err
		}
	} else {
		if changed {
			if err := admin.EditWith(ctx, l.Repo, e.Branch, e.Path, string(content), msg); err != nil {
				return LabelResult{}, err
			}
		}
		if err := admin.Merge(ctx, l.Repo, e.Branch); err != nil {
			return LabelResult{}, err
		}
		res.Merged, res.Changed = true, true
	}
	res.Entry = Entry{Outcome: o, Path: e.Path}
	return res, nil
}

func sameOutcome(a, b contract.Outcome) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return bytes.Equal(ja, jb)
}

func prRef(pr *port.PR) string {
	if pr == nil {
		return ""
	}
	if pr.URL != "" {
		return pr.URL
	}
	return pr.ID
}
