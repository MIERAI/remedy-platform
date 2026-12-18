// Package ledger: port.Ledger over a private git data repo (design §7.2).
//
// Layout (the data repo's README):
//
//	outcomes/<yyyy>/<incident>.json   contract.Outcome (the mitigation track: <incident>.mitigation.json)
//	cases/<category>/<id>.json        contract.Case
//	rules/<id>.yaml                   rule instances (written by humans / experience migration)
//
// Writes never go to the default branch directly: RecordOutcome writes the files on a branch and opens
// a PR through the Forge, so experience enters the library only after a human looked at it. Reads see
// only what was merged into the default branch.
package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Ledger implements port.Ledger.
type Ledger struct {
	Forge port.Forge
	Repo  string // data repo id on the forge (localgit: absolute path)
	Now   func() time.Time
}

var _ port.Ledger = (*Ledger)(nil)

// New returns a ledger on repo.
func New(f port.Forge, repo string) *Ledger { return &Ledger{Forge: f, Repo: repo} }

func (l *Ledger) now() time.Time {
	if l.Now != nil {
		return l.Now().UTC()
	}
	return time.Now().UTC()
}

var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func checkName(kind, s string) error {
	if !safeName.MatchString(s) || strings.Contains(s, "..") {
		return fmt.Errorf("ledger: %s %q is not a safe file name", kind, s)
	}
	return nil
}

// OutcomePath: where an outcome lives in the data repo.
func OutcomePath(o contract.Outcome) string {
	return filepath.ToSlash(filepath.Join("outcomes", o.At.UTC().Format("2006"), o.LedgerKey()+".json"))
}

// CasePath: where a case lives in the data repo.
func CasePath(category, id string) string {
	return filepath.ToSlash(filepath.Join("cases", category, id+".json"))
}

// Branch: the data-repo branch of an incident's outcome.
func Branch(o contract.Outcome) string {
	return "remedy/ledger-" + o.LedgerKey() + "-" + o.State
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// RecordOutcome writes the outcome (and the case, when given) on a branch and opens a PR. When a PR for
// the same incident and state is already open, that PR is returned unchanged.
func (l *Ledger) RecordOutcome(ctx context.Context, o contract.Outcome, c *contract.Case) (port.PR, error) {
	if o.Schema == "" {
		o.Schema = contract.SchemaOutcome
	}
	if o.At.IsZero() {
		o.At = l.now()
	}
	o.At = o.At.UTC()
	if err := checkName("incident", o.Incident); err != nil {
		return port.PR{}, err
	}
	if o.State == "" {
		return port.PR{}, errors.New("ledger: outcome without state")
	}
	if err := checkName("state", o.State); err != nil {
		return port.PR{}, err
	}
	category := o.Category
	if c != nil {
		if c.Schema == "" {
			c.Schema = contract.SchemaCase
		}
		if category == "" {
			category = c.Expect.Category
		}
		if category == "" {
			category = "uncategorized"
		}
		if err := checkName("category", category); err != nil {
			return port.PR{}, err
		}
		if err := checkName("case id", c.ID); err != nil {
			return port.PR{}, err
		}
	}
	branch := Branch(o)
	if pr, err := l.Forge.FindByBranch(ctx, l.Repo, branch); err != nil {
		return port.PR{}, err
	} else if pr != nil && pr.State == "open" {
		return *pr, nil
	}
	wd, err := l.Forge.Checkout(ctx, l.Repo)
	if err != nil {
		return port.PR{}, err
	}
	defer os.RemoveAll(wd)
	files := []string{OutcomePath(o)}
	if err := writeJSON(filepath.Join(wd, OutcomePath(o)), o); err != nil {
		return port.PR{}, err
	}
	if c != nil {
		files = append(files, CasePath(category, c.ID))
		if err := writeJSON(filepath.Join(wd, CasePath(category, c.ID)), c); err != nil {
			return port.PR{}, err
		}
	}
	return l.Forge.Open(ctx, l.Repo, branch, Title(o), Body(o, files), wd)
}

var stateNames = map[string]string{
	contract.OutcomeResolved:        "已解决(效果确认通过)",
	contract.OutcomeNotEffective:    "修法无效",
	contract.OutcomeRejected:        "提案被拒绝",
	contract.OutcomeNoFix:           "不修(外部原因)",
	contract.OutcomeReportOnly:      "只出了报告",
	contract.OutcomeMitigated:       "止血(症状暂时消失, 根因未除)",
	contract.OutcomeRegressed:       "回退(上线后变差, 已提撤销)",
	contract.OutcomeRevertWrong:     "复查: 撤销错了(撤销后新告警还在或原症状回来, 不是修法引起)",
	contract.OutcomeRevertConfirmed: "复查: 撤销对了(撤销后新告警停了, 原症状没回来)",
}

// Title of a ledger PR.
func Title(o contract.Outcome) string {
	return fmt.Sprintf("[remedy] 经验库: %s %s", o.Incident, stateText(o.State))
}

func stateText(s string) string {
	if t := stateNames[s]; t != "" {
		return t
	}
	return s
}

// labelSourceText: Outcome.LabelSource for the PR body (the accuracy gate's cold start).
func labelSourceText(s string) string {
	switch s {
	case contract.LabelMerge:
		return "合并(人合并了冷启动 PR, 由平台的验证结果定对错)"
	case contract.LabelReject:
		return "拒绝(人关闭冷启动 PR 时写了诊断错 / 修法错)"
	case contract.LabelAudit:
		return "抽查: 请人在 human 里选 correct 或 incorrect, 平台没有代填"
	}
	return s
}

// Body of a ledger PR (Chinese).
func Body(o contract.Outcome, files []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "事件 `%s` 结束了,把结果记进经验库。合并之后,它才会计入准确率(design §5)。\n\n", o.Incident)
	b.WriteString("| 项目 | 值 |\n|---|---|\n")
	row := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "| %s | %s |\n", k, strings.ReplaceAll(v, "|", `\|`))
		}
	}
	row("结果", stateText(o.State))
	if o.Track == contract.TrackMitigation {
		row("轨道", "止血(mitigation; 准确率按止血操作单独计算)")
	}
	row("提案", o.Proposal)
	row("类别", o.Category)
	row("修复层", string(o.Layer))
	row("诊断者", o.By)
	row("模型", o.Model)
	row("PR", o.PR)
	if o.Observed != nil {
		row("确认时的观测值", fmt.Sprint(*o.Observed))
	}
	row("人的判断", o.Human)
	row("标签来源", labelSourceText(o.LabelSource))
	row("数据分类", o.DataClass)
	if o.GateBypassed {
		row("闸门", "实验室旁路放行(gate.lab_bypass): 永远不算准确率样本")
	}
	row("备注", o.Note)
	b.WriteString("\n文件:\n\n")
	for _, f := range files {
		fmt.Fprintf(&b, "- `%s`\n", f)
	}
	b.WriteString("\n请确认诊断是否正确(`human`: correct / incorrect / unknown),需要时直接改文件再合并。\n\n---\n由 remedy-platform 生成。永远不会自动合并。\n")
	return b.String()
}

// Outcomes reads merged outcomes from the default branch, newest first. Empty category / by = any;
// limit <= 0 = all.
func (l *Ledger) Outcomes(ctx context.Context, category, by string, limit int) ([]contract.Outcome, error) {
	wd, err := l.Forge.Checkout(ctx, l.Repo)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(wd)
	var out []contract.Outcome
	root := filepath.Join(wd, "outcomes")
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return filepath.SkipDir
		}
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".json") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var o contract.Outcome
		if err := json.Unmarshal(b, &o); err != nil {
			rel, _ := filepath.Rel(wd, p)
			return fmt.Errorf("ledger: %s: %w", rel, err)
		}
		if (category == "" || o.Category == category) && (by == "" || o.By == by) {
			out = append(out, o)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.After(out[j].At)
		}
		return out[i].Incident > out[j].Incident
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
