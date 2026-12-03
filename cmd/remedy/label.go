package main

// remedy label: the human labels diagnoses (design §5). The accuracy gate counts only outcomes on the
// ledger's default branch with human: correct | incorrect; this command lists what still needs a
// label, and `set` writes the label and brings the outcome onto the default branch (merging its
// ledger PR on a local git ledger; on GitHub the PR must be merged there by a human).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/forge/github"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/ledger"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/server"
	"github.com/MIERAI/remedy-platform/internal/store"
)

func init() {
	register("label", "人工标注诊断(准确率闸门的样本): list|set|show --config remedy.yaml", func(args []string) error {
		return runLabel(context.Background(), os.Stdout, args)
	})
}

const labelUsage = `usage:
  remedy label list [--all] --config remedy.yaml
  remedy label set  <事件> correct|incorrect|unknown [--note 文字] [--actual 类别] --config remedy.yaml
  remedy label show <事件> --config remedy.yaml
  (<事件>.mitigation = 这个事件的止血修法, 单独标注)`

// labelArgs: positional args and flags in any order (flags: --config, --note, --actual take a value;
// --all does not).
type labelArgs struct {
	pos                  []string
	config, note, actual string
	all                  bool
}

func parseLabelArgs(args []string) (labelArgs, error) {
	a := labelArgs{config: "remedy.yaml"}
	for i := 0; i < len(args); i++ {
		s := args[i]
		if !strings.HasPrefix(s, "-") || s == "-" {
			a.pos = append(a.pos, s)
			continue
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(s, "-"), "=")
		var dst *string
		switch name {
		case "all":
			if hasVal {
				return a, fmt.Errorf("--all takes no value")
			}
			a.all = true
			continue
		case "config":
			dst = &a.config
		case "note":
			dst = &a.note
		case "actual":
			dst = &a.actual
		default:
			return a, fmt.Errorf("unknown flag %s\n%s", s, labelUsage)
		}
		if !hasVal {
			if i+1 >= len(args) {
				return a, fmt.Errorf("%s needs a value", s)
			}
			i++
			val = args[i]
		}
		*dst = val
	}
	return a, nil
}

// labelEnv: what the label commands need from the config.
type labelEnv struct {
	ledger  *ledger.Ledger
	reports string // "" = no reports directory
	state   string // "" = no store
}

// ledgerForge: the forge of a ledger repo id. Local git ledgers get the localgit forge itself (it can
// merge on the human's command); GitHub ledgers get the github forge (it cannot).
func ledgerForge(repo string) port.Forge {
	if filepath.IsAbs(repo) {
		return localgit.New()
	}
	return github.New()
}

func loadLabelEnv(path string) (*labelEnv, error) {
	c, err := server.LoadConfig(path)
	if err != nil {
		return nil, err
	}
	repo := c.LedgerRepo()
	if repo == "" {
		return nil, fmt.Errorf("%s: ledger.repo is not set: nothing to label", path)
	}
	env := &labelEnv{ledger: ledger.New(ledgerForge(repo), repo)}
	if c.Reports != "" {
		env.reports = c.Path(c.Reports)
	}
	if c.State != "" {
		env.state = c.Path(c.State)
	}
	return env, nil
}

// reportPath: the report-only report of an incident (<reports>/<date>/<incident>.md), or "".
func (e *labelEnv) reportPath(incident string) string {
	if e.reports == "" {
		return ""
	}
	m, _ := filepath.Glob(filepath.Join(e.reports, "*", incident+".md"))
	if len(m) == 0 {
		return ""
	}
	return m[len(m)-1]
}

// incidents: the store's incidents by id (for the rule id / model and creation time), when the store
// exists. Best effort: a missing or unreadable store only means less detail.
func (e *labelEnv) incidents(ctx context.Context, ids []string) map[string]port.Incident {
	out := map[string]port.Incident{}
	if e.state == "" {
		return out
	}
	db := filepath.Join(e.state, "remedy.db")
	if _, err := os.Stat(db); err != nil {
		return out
	}
	st, err := store.Open(ctx, db)
	if err != nil {
		return out
	}
	defer st.Close()
	for _, id := range ids {
		if inc, err := st.GetIncident(ctx, id); err == nil && inc != nil {
			out[id] = *inc
		}
	}
	return out
}

func runLabel(ctx context.Context, out io.Writer, args []string) error {
	if len(args) < 1 {
		return errors.New(labelUsage)
	}
	a, err := parseLabelArgs(args[1:])
	if err != nil {
		return err
	}
	switch args[0] {
	case "list":
		if len(a.pos) != 0 {
			return errors.New(labelUsage)
		}
		env, err := loadLabelEnv(a.config)
		if err != nil {
			return err
		}
		return labelList(ctx, out, env, a.all)
	case "set":
		if len(a.pos) != 2 {
			return errors.New(labelUsage)
		}
		env, err := loadLabelEnv(a.config)
		if err != nil {
			return err
		}
		return labelSet(ctx, out, env, a.pos[0], ledger.LabelInput{Human: a.pos[1], Note: a.note, Actual: a.actual})
	case "show":
		if len(a.pos) != 1 {
			return errors.New(labelUsage)
		}
		env, err := loadLabelEnv(a.config)
		if err != nil {
			return err
		}
		return labelShow(ctx, out, env, a.pos[0])
	default:
		return errors.New(labelUsage)
	}
}

func labelList(ctx context.Context, out io.Writer, env *labelEnv, all bool) error {
	entries, err := env.ledger.Entries(ctx)
	if err != nil {
		return err
	}
	var show []ledger.Entry
	var ids []string
	for _, e := range entries {
		if all || e.Pending() {
			show = append(show, e)
			ids = append(ids, e.Outcome.Incident)
		}
	}
	if len(show) == 0 {
		if all {
			fmt.Fprintln(out, "(经验库里没有 outcome)")
		} else {
			fmt.Fprintln(out, "(没有待标注的诊断)")
		}
		return nil
	}
	incs := env.incidents(ctx, ids)
	for _, e := range show {
		fmt.Fprintln(out, labelLine(e, incs[e.Outcome.Incident], env.reportPath(e.Outcome.Incident)))
	}
	if !all {
		fmt.Fprintf(out, "共 %d 条待标注。标注: remedy label set <事件> correct|incorrect|unknown [--note 文字] [--actual 类别] --config ...\n", len(show))
	}
	return nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// diagnosedBy: rule:<id> / ai:<model> when the store knows, else the outcome's by.
func diagnosedBy(o contract.Outcome, inc port.Incident) string {
	if d := inc.Diagnosis; d != nil {
		switch {
		case d.Rule != "":
			return d.By + ":" + d.Rule
		case d.Model != "":
			return d.By + ":" + d.Model
		}
	}
	return orDash(o.By)
}

func labelLine(e ledger.Entry, inc port.Incident, report string) string {
	o := e.Outcome
	created := o.At
	if !inc.CreatedAt.IsZero() {
		created = inc.CreatedAt
	}
	where := "main"
	if !e.Merged() {
		where = "未合并:" + e.Branch
	}
	cat := orDash(o.Category)
	if o.Layer != "" {
		cat += "/" + string(o.Layer)
	}
	parts := []string{
		o.LedgerKey(),
		created.UTC().Format("2006-01-02 15:04Z"),
		cat,
		diagnosedBy(o, inc),
		o.State,
		"human=" + orDash(o.Human),
		where,
	}
	if report != "" {
		parts = append(parts, "报告="+report)
	}
	return strings.Join(parts, "  ")
}

func labelSet(ctx context.Context, out io.Writer, env *labelEnv, incident string, in ledger.LabelInput) error {
	res, err := env.ledger.Label(ctx, incident, in)
	if errors.Is(err, ledger.ErrNeedsMerge) {
		return fmt.Errorf("事件 %s 的 outcome 还在经验库 PR 上(%s)。GitHub 上的 PR 由人在 GitHub 上改 human 字段并合并,本命令不会合并", incident, prOf(res.Entry))
	}
	if err != nil {
		return err
	}
	switch {
	case !res.Changed:
		fmt.Fprintf(out, "%s 已经是 human=%s(默认分支),没有改动\n", incident, res.Entry.Outcome.Human)
	case res.Merged:
		fmt.Fprintf(out, "已标注 %s human=%s,并合并了经验库分支,outcome 已在默认分支 (%s)\n", incident, res.Entry.Outcome.Human, res.Entry.Path)
	default:
		fmt.Fprintf(out, "已标注 %s human=%s (%s)\n", incident, res.Entry.Outcome.Human, res.Entry.Path)
	}
	return nil
}

func prOf(e ledger.Entry) string {
	if e.PR == nil {
		return e.Branch
	}
	if e.PR.URL != "" {
		return e.PR.URL
	}
	return e.Branch
}

func labelShow(ctx context.Context, out io.Writer, env *labelEnv, incident string) error {
	entries, err := env.ledger.Entries(ctx)
	if err != nil {
		return err
	}
	e, ok := ledger.Find(entries, incident)
	if !ok {
		return fmt.Errorf("经验库里没有事件 %s 的 outcome", incident)
	}
	js, err := json.MarshalIndent(e.Outcome, "", "  ")
	if err != nil {
		return err
	}
	where := "默认分支"
	if !e.Merged() {
		where = "未合并的经验库分支 " + e.Branch
	}
	fmt.Fprintf(out, "文件: %s (%s)\n", e.Path, where)
	if r := env.reportPath(incident); r != "" {
		fmt.Fprintf(out, "报告: %s\n", r)
	} else {
		fmt.Fprintln(out, "报告: (没有)")
	}
	fmt.Fprintf(out, "%s\n", js)
	return nil
}
