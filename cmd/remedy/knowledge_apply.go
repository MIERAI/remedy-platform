package main

// remedy knowledge apply: the status changes the knowledge_policy gives (remedy knowledge stats' RULE column), applied
// to the entries' files in the data repository through a status PR (architecture v2 A4, design §7.6). A dry run by
// default: the transitions and the files they would change are printed, nothing is written. With --pr each applicable
// transition becomes one PR on the repository (the envelope's status and a history line; the PR body carries the
// statistics). The command never merges: the lab's runner or a human merges, and the change takes effect at the next
// load. Only rule files of the repository's rules/ are changed; product entries are lowered with the override file.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/knowledge"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/server"
)

// applyResult: one planned transition and what happened to it.
type applyResult struct {
	knowledge.Transition
	File   string `json:"file,omitempty"`   // the entry's file, relative to the repository
	Branch string `json:"branch,omitempty"` // the status PR's branch
	PR     string `json:"pr,omitempty"`     // the opened PR (--pr)
	State  string `json:"state"`            // planned | opened | skipped
}

func runKnowledgeApply(out io.Writer, args []string, now time.Time) error {
	const usage = "usage: remedy knowledge apply (--ledger REPO | --dir DIR) [--repo REPO] [--config remedy.yaml | --rules dir[,dir…]] [--only id[,id…]] [--pr] [--json]"
	fs := flag.NewFlagSet("knowledge apply", flag.ContinueOnError)
	fs.String("config", "remedy.yaml", "配置文件(条目、knowledge_policy; 没给 --ledger/--dir 时用 ledger.repo)")
	fs.String("rules", "", "不读配置: 这些规则目录(逗号分隔); 阈值用默认值")
	fs.String("ledger", "", "结果所在的数据仓库(绝对路径 = 本地 git, owner/repo = GitHub)")
	fs.String("dir", "", "结果所在的普通目录(<目录>/outcomes/…)")
	repoFlag := fs.String("repo", "", "条目文件所在、状态 PR 开在的数据仓库(rules/<条目>.yaml; 默认 = --ledger)")
	only := fs.String("only", "", "只处理这些条目编号(逗号分隔)")
	openPR := fs.Bool("pr", false, "真的开状态 PR(每个条目一个; 不合并)。不加 = 只打印计划")
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New(usage)
	}
	// The statistics: exactly what remedy knowledge stats computes, from the same flags.
	var statsArgs []string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "config", "rules", "ledger", "dir":
			statsArgs = append(statsArgs, "--"+f.Name, f.Value.String())
		}
	})
	var sb strings.Builder
	if err := runKnowledgeStats(&sb, append(statsArgs, "--json"), now); err != nil {
		return err
	}
	var rep knowledge.StatsReport
	if err := json.Unmarshal([]byte(sb.String()), &rep); err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, id := range strings.Split(*only, ",") {
		if id = strings.TrimSpace(id); id != "" {
			keep[id] = true
		}
	}
	repo := *repoFlag
	if repo == "" {
		repo = fs.Lookup("ledger").Value.String()
	}
	if repo != "" {
		if _, err := os.Stat(repo); err == nil {
			repo, _ = filepath.Abs(repo)
		}
	}
	if *openPR && repo == "" {
		return errors.New("knowledge apply: --pr needs the data repository (--repo or --ledger)")
	}
	plan := knowledge.Plan(rep)
	if f := fs.Lookup("rules"); f.Value.String() == "" { // knowledge_policy.dormant: a demotion names its replacement
		c, err := server.LoadConfig(fs.Lookup("config").Value.String())
		if err != nil {
			return err
		}
		if _, on := c.DormantPolicy(); on {
			set, err := c.KnowledgeNow()
			if err != nil {
				return err
			}
			knowledge.PlanReplacements(plan, set, rep)
		}
	}
	var results []applyResult
	for _, t := range plan {
		if len(keep) > 0 && !keep[t.ID] {
			continue
		}
		results = append(results, applyResult{Transition: t, State: "planned",
			Branch: fmt.Sprintf("knowledge-status/%s-v%s-%s", t.ID, t.Version, t.To)})
	}
	ctx := context.Background()
	if repo != "" && len(results) > 0 {
		forge := ledgerForge(repo)
		for i := range results {
			if err := applyOne(ctx, forge, repo, &results[i], *openPR, now); err != nil {
				return err
			}
		}
	}
	for i := range results {
		if results[i].Skip != "" {
			results[i].State = "skipped"
		}
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(results)
	}
	printApply(out, rep, results, repo, *openPR)
	return nil
}

// applyOne: find the entry's file in a checkout of the repository's default branch, apply the transition to its
// envelope and, with openPR, open the status PR. Not applicable (Skip set): another kind, no file in rules/, the file
// disagrees with the statistics (version, status), or a status PR for it is already open.
func applyOne(ctx context.Context, forge port.Forge, repo string, r *applyResult, openPR bool, now time.Time) error {
	if r.Skip != "" {
		return nil
	}
	if pr, err := forge.FindByBranch(ctx, repo, r.Branch); err != nil {
		return err
	} else if pr != nil && pr.State == "open" {
		r.Skip, r.PR = "a status PR is already open", pr.ID
		return nil
	}
	wd, err := forge.Checkout(ctx, repo)
	if err != nil {
		return err
	}
	defer os.RemoveAll(wd)
	rel, raw, env, err := findRuleFile(wd, r.ID)
	if err != nil {
		return err
	}
	if rel == "" {
		r.Skip = "no rules/ file of the data repository holds it (a product entry: lower it with knowledge_runtime.overrides)"
		return nil
	}
	r.File = rel
	if env == nil {
		r.Skip = "the file has no knowledge envelope"
		return nil
	}
	e := *env
	if err := r.Apply(&e, r.Branch, now); err != nil {
		r.Skip = err.Error()
		return nil
	}
	if !openPR {
		return nil
	}
	b, err := knowledge.WithEnvelope(raw, e, rel)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(wd, filepath.FromSlash(rel)), b, 0o644); err != nil {
		return err
	}
	title := i18n.T("kn.apply.title", r.ID, r.Version, r.From, r.To)
	body := applyBody(r)
	pr, err := forge.Open(ctx, repo, r.Branch, title, body, wd)
	if err != nil {
		return err
	}
	r.PR, r.State = pr.ID, "opened"
	return nil
}

// findRuleFile: the rules/*.yaml file of the checkout that holds rule id ("" = none), its bytes and envelope.
func findRuleFile(wd, id string) (string, []byte, *contract.KnowledgeEnvelope, error) {
	paths, err := filepath.Glob(filepath.Join(wd, "rules", "*.yaml"))
	if err != nil {
		return "", nil, nil, err
	}
	more, _ := filepath.Glob(filepath.Join(wd, "rules", "*.yml"))
	paths = append(paths, more...)
	sort.Strings(paths)
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			return "", nil, nil, err
		}
		rs, err := rule.Parse(raw, p)
		if err != nil || len(rs) != 1 || rs[0].ID != id {
			continue // a file the apply cannot rewrite (several documents) or another rule
		}
		rel, _ := filepath.Rel(wd, p)
		return filepath.ToSlash(rel), raw, rs[0].Knowledge, nil
	}
	return "", nil, nil, nil
}

func applyBody(r *applyResult) string {
	b := r.Basis
	var sb strings.Builder
	fmt.Fprintln(&sb, i18n.T("kn.apply.body", r.Ref, r.From, r.To, r.File))
	fmt.Fprintln(&sb)
	fmt.Fprintf(&sb, "- %s\n", r.Why)
	fmt.Fprintln(&sb, i18n.T("kn.apply.counts", b.Hits, b.Verifications, b.VerifiedCures, b.RolloutOnly, b.Failures,
		b.Last.Failures, b.Last.Verifications))
	fmt.Fprintln(&sb, i18n.T("kn.apply.shadow", b.ShadowCorrect, b.ShadowWrong, b.ShadowUndecided, b.ShadowStreak,
		b.ShadowLast.Failures, b.ShadowLast.Verifications))
	fmt.Fprintln(&sb)
	fmt.Fprintln(&sb, i18n.T("pr.footer"))
	return sb.String()
}

func printApply(out io.Writer, rep knowledge.StatsReport, rs []applyResult, repo string, openPR bool) {
	mode := "dry run: nothing written (add --pr to open the status PRs)"
	if openPR {
		mode = "status PRs opened on " + repo + " (never merged here)"
	}
	if repo == "" {
		mode = "dry run without a repository: files not looked up (give --repo or --ledger)"
	}
	fmt.Fprintf(out, "knowledge apply (%s), %d outcomes: %s\n", rep.Policy.Ref(), rep.Totals.Outcomes, mode)
	if len(rs) == 0 {
		fmt.Fprintln(out, "no entry's policy status differs from its status")
		return
	}
	for _, r := range rs {
		fmt.Fprintf(out, "\n%s  %s → %s  [%s]\n  %s\n", r.Ref, r.From, r.To, r.State, r.Why)
		if r.Replacement != "" {
			fmt.Fprintf(out, "  replacement %s\n", r.Replacement)
		}
		if r.File != "" {
			fmt.Fprintf(out, "  file %s, branch %s\n", r.File, r.Branch)
		}
		if r.PR != "" {
			fmt.Fprintf(out, "  PR %s\n", r.PR)
		}
		if r.Skip != "" {
			fmt.Fprintf(out, "  skipped: %s\n", r.Skip)
		}
	}
}
