package runbook

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// Pusher: replace the platform's own PR branch (forge/github.Forge.Push).
type Pusher interface {
	Push(ctx context.Context, repo, branch, title, workdir string) error
}

// BranchReader: a file on a branch (forge/github.Forge.ReadFile); nil content = not there.
type BranchReader interface {
	ReadFile(ctx context.Context, repo, ref, path string) ([]byte, error)
}

// Publisher: one runbook = one file = one PR (branch remedy/runbook-<slug>). Dedupe: an open PR for the same
// file is updated (its branch replaced, keeping what humans wrote on it outside the markers); a file already on
// the default branch is updated in place by a new PR; unchanged content opens nothing.
type Publisher struct {
	Forge  port.Forge
	Push   Pusher
	Reader BranchReader
	Repo   string
	Dir    string // directory of runbooks in the repo, e.g. docs/runbooks
	Footer string // appended to the PR body
}

// Actions.
const (
	ActionOpened    = "opened"
	ActionUpdated   = "updated"
	ActionUnchanged = "unchanged"
)

// Result of one publish.
type Result struct {
	Action string
	Path   string
	PR     *port.PR
}

// Branch: the PR branch of a slug.
func Branch(slug string) string { return "remedy/runbook-" + slug }

// Publish opens or updates the runbook PR of a draft.
func (p *Publisher) Publish(ctx context.Context, d Draft) (Result, error) {
	rel := filepath.ToSlash(filepath.Join(p.Dir, d.Slug+".md"))
	res := Result{Path: rel}
	branch := Branch(d.Slug)
	open, err := p.Forge.FindByBranch(ctx, p.Repo, branch)
	if err != nil {
		return res, err
	}
	if open != nil && open.State != "open" {
		open = nil
	}
	wd, err := p.Forge.Checkout(ctx, p.Repo)
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(wd)
	full := filepath.Join(wd, filepath.FromSlash(rel))
	base, err := os.ReadFile(full)
	if err != nil && !os.IsNotExist(err) {
		return res, err
	}
	onDefault := string(base)
	if open != nil && p.Reader != nil { // human edits on the PR branch outside the markers survive
		b, err := p.Reader.ReadFile(ctx, p.Repo, branch, rel)
		if err != nil {
			return res, err
		}
		if b != nil {
			base = b
		}
	}
	content := Merge(string(base), d.Body)
	same := func(a, b string) bool { return StripProse(a) == StripProse(b) }
	if same(content, string(base)) && (open != nil || same(content, onDefault)) {
		res.Action, res.PR = ActionUnchanged, open
		return res, nil
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return res, err
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		return res, err
	}
	title := fmt.Sprintf("runbook draft: %s/%s %s (%d incidents)", orDefault(d.Signature.App, "-"), d.Signature.Workload, d.Signature.Category, len(d.Records))
	if open != nil {
		if p.Push == nil {
			return res, fmt.Errorf("runbook: an open PR %s needs a forge that can update its branch", open.URL)
		}
		if err := p.Push.Push(ctx, p.Repo, branch, title, wd); err != nil {
			return res, err
		}
		if err := p.Forge.Comment(ctx, p.Repo, open.ID, fmt.Sprintf("草稿已按 %d 个事件重新生成（标记之外的内容保留）。", len(d.Records))); err != nil {
			return res, err
		}
		res.Action, res.PR = ActionUpdated, open
		return res, nil
	}
	pr, err := p.Forge.Open(ctx, p.Repo, branch, title, p.body(d, rel, onDefault != ""), wd)
	if err != nil {
		return res, err
	}
	res.Action, res.PR = ActionOpened, &pr
	return res, nil
}

func (p *Publisher) body(d Draft, rel string, update bool) string {
	var b strings.Builder
	verb := "新建"
	if update {
		verb = "更新"
	}
	fmt.Fprintf(&b, "## 这是什么\n\nremedy-platform 发现 %d 个同类事件（类别 `%s`，workload `%s/%s`），把它们汇总成 runbook 草稿，%s `%s`。\n\n",
		len(d.Records), d.Signature.Category, orDefault(d.Signature.App, "-"), d.Signature.Workload, verb, rel)
	b.WriteString("## 怎么生成的\n\n")
	b.WriteString("- 症状、证据查询、诊断步骤、修法、确认、事件列表都从事件记录**确定性地**生成（同样的事件 → 同样的文字）；模型最多只写「概要」里注明的一段。\n")
	b.WriteString("- 同一个 runbook 只有一个文件、一个 PR：事件再增加时更新这个 PR（标记之外人写的内容保留），不会开第二个。\n")
	b.WriteString("- 这是草稿：步骤要人核对过才是操作手册。合并后由 docs-platform 的一致性检查保鲜（指标名、标签、文件名变了会被标出来）。\n\n")
	b.WriteString("## 事件\n\n")
	for _, r := range d.Records {
		fmt.Fprintf(&b, "- %s（%s，%s）\n", r.Incident.ID, r.Incident.Symptom.StartsAt.UTC().Format("2006-01-02"), orDefault(r.Incident.Symptom.Target.Namespace, "-"))
	}
	if p.Footer != "" {
		b.WriteString("\n" + p.Footer + "\n")
	}
	return b.String()
}
