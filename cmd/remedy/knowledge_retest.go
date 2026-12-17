package main

// remedy knowledge retest: the periodic offline re-test of dormant (demoted) rule entries (design §7.6「休眠与唤醒」,
// knowledge_policy.dormant). Each dormant rule is replayed on the most recent cases of the ledger that have a verified
// answer; where the active path failed and the dormant rule gives the verified answer it would now be right. Enough of
// those with no wrong fire → wake to shadow, through a status PR (--pr; never merged here) like remedy knowledge apply.
// A dry run by default. Meant to run on a schedule (a cron / launchd job of the operator), after the ledger has grown.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/knowledge"
	"github.com/MIERAI/remedy-platform/internal/server"
)

// retestResult: one dormant entry's re-test and, when it wakes, its status change.
type retestResult struct {
	knowledge.RetestResult
	Apply *applyResult `json:"apply,omitempty"`
}

func runKnowledgeRetest(out io.Writer, args []string, now time.Time) error {
	const usage = "usage: remedy knowledge retest (--ledger REPO | --dir DIR) [--repo REPO] [--config remedy.yaml | --rules dir[,dir…]] [--recent N] [--pr] [--json]"
	fs := flag.NewFlagSet("knowledge retest", flag.ContinueOnError)
	cfgPath := fs.String("config", "remedy.yaml", "配置文件(条目和覆盖文件、knowledge_policy 及其 dormant 一节; 没给 --ledger/--dir 时用 ledger.repo)")
	rules := fs.String("rules", "", "不读配置: 这些规则目录(逗号分隔); 阈值用默认值")
	repo := fs.String("ledger", "", "数据仓库(读默认分支上的 outcomes/ 和 cases/)")
	dir := fs.String("dir", "", "数据仓库布局的普通目录")
	repoFlag := fs.String("repo", "", "条目文件所在、状态 PR 开在的数据仓库(默认 = --ledger)")
	recent := fs.Int("recent", 0, "只看最近这么多个有已验证答案的案例(默认 = knowledge_policy.dormant.recent)")
	openPR := fs.Bool("pr", false, "唤醒的条目真的开状态 PR(每个一个; 不合并)。不加 = 只打印")
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 || (*repo != "" && *dir != "") {
		return errors.New(usage)
	}
	policy, dormant := knowledge.DefaultPolicy, knowledge.DefaultDormant
	var c *server.Config
	var set *knowledge.Set
	var err error
	if *rules != "" {
		set, err = server.LoadKnowledge(strings.Split(*rules, ","), "", "")
	} else if c, err = server.LoadConfig(*cfgPath); err == nil {
		var on bool
		if dormant, on = c.DormantPolicy(); !on {
			return fmt.Errorf("knowledge retest: knowledge_policy.dormant is off in %s", *cfgPath)
		}
		policy = c.KnowledgePolicy()
		set, err = c.KnowledgeNow()
	}
	if err != nil {
		return err
	}
	if *recent > 0 {
		dormant.Recent = *recent
	}
	ctx := context.Background()
	data, err := screenData(ctx, *repo, *dir, c, *cfgPath)
	if err != nil {
		return err
	}
	sleeping, active, err := knowledge.Dormant(set)
	if err != nil {
		return err
	}
	cases := knowledge.RetestCases(ctx, data.Outcomes, data.Cases, active, dormant)
	target := *repoFlag
	if target == "" {
		target = *repo
	}
	if target != "" {
		if _, err := os.Stat(target); err == nil {
			target, _ = filepath.Abs(target)
		}
	}
	if *openPR && target == "" {
		return errors.New("knowledge retest: --pr needs the data repository (--repo or --ledger)")
	}
	var results []retestResult
	for _, e := range sleeping {
		rr := retestResult{RetestResult: knowledge.Retest(ctx, e, cases, policy, dormant)}
		if rr.Wake {
			t := knowledge.WakeTransition(e, rr.RetestResult)
			a := &applyResult{Transition: t, State: "planned", Branch: fmt.Sprintf("knowledge-status/%s-v%s-%s", t.ID, t.Version, t.To)}
			if target != "" {
				if err := applyOne(ctx, ledgerForge(target), target, a, *openPR, now); err != nil {
					return err
				}
				if a.File == "" && a.Skip != "" && a.PR == "" {
					a.Skip = "no rules/ file of the data repository holds it (a product entry demoted by knowledge_runtime.overrides: remove its line to wake it)"
				}
			}
			if a.Skip != "" {
				a.State = "skipped"
			}
			rr.Apply = a
		}
		results = append(results, rr)
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(results)
	}
	failed := 0
	for _, c := range cases {
		if c.ActiveFailed {
			failed++
		}
	}
	fmt.Fprintf(out, "knowledge retest (%s): %d dormant rule entries, %d recent cases with a verified answer (%d where the active path failed)\n",
		policy.Ref(), len(sleeping), len(cases), failed)
	for _, r := range results {
		verdict := "stays dormant"
		if r.Wake {
			verdict = "WAKE → shadow"
		}
		fmt.Fprintf(out, "\n%s  %s\n  %s\n", r.Ref, verdict, r.Why)
		if a := r.Apply; a != nil {
			if a.File != "" {
				fmt.Fprintf(out, "  file %s, branch %s [%s]\n", a.File, a.Branch, a.State)
			}
			if a.PR != "" {
				fmt.Fprintf(out, "  PR %s\n", a.PR)
			}
			if a.Skip != "" {
				fmt.Fprintf(out, "  skipped: %s\n", a.Skip)
			}
		}
	}
	return nil
}
