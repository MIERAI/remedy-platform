package main

// remedy knowledge stats: hits and verification results per knowledge entry version, counted from the outcomes
// (architecture v2 A4, step 4, design §7.6), and the shadow verdicts of each entry against the verified cause. Offline
// and read-only: the status the knowledge_policy would give is shown, nothing is applied. A future step applies it:
// the platform opens a status PR on the data repository (the entry's envelope status + a history line), which
// auto-merges in the lab and goes to human review elsewhere.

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
	"text/tabwriter"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/knowledge"
	"github.com/MIERAI/remedy-platform/internal/learn"
	"github.com/MIERAI/remedy-platform/internal/ledger"
	"github.com/MIERAI/remedy-platform/internal/server"
)

func runKnowledgeStats(out io.Writer, args []string, now time.Time) error {
	const usage = "usage: remedy knowledge stats [--ledger REPO | --dir DIR] [--config remedy.yaml | --rules dir[,dir…]] [--json]"
	fs := flag.NewFlagSet("knowledge stats", flag.ContinueOnError)
	cfgPath := fs.String("config", "remedy.yaml", "配置文件(条目: rules、differential.trees、domain.checklist; 结果: 没给 --ledger/--dir 时用 ledger.repo)")
	rules := fs.String("rules", "", "不读配置: 这些规则目录(逗号分隔) + 内置的判断树和相近故障清单")
	repo := fs.String("ledger", "", "结果所在的数据仓库(绝对路径 = 本地 git, owner/repo = GitHub; 读默认分支上已合并的 outcomes/)")
	dir := fs.String("dir", "", "结果所在的普通目录(数据仓库的布局: <目录>/outcomes/…; 如 remedy eval 导出的)")
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 || (*repo != "" && *dir != "") {
		return errors.New(usage)
	}
	var c *server.Config
	loadCfg := func() (*server.Config, error) {
		if c != nil {
			return c, nil
		}
		var err error
		c, err = server.LoadConfig(*cfgPath)
		return c, err
	}
	var set *knowledge.Set
	var err error
	if *rules != "" {
		set, err = server.LoadKnowledge(strings.Split(*rules, ","), "", "")
	} else {
		if _, err = loadCfg(); err != nil {
			return err
		}
		set, err = c.Knowledge()
	}
	if err != nil {
		return err
	}
	var outs []contract.Outcome
	switch {
	case *dir != "":
		if _, err = os.Stat(*dir); err == nil {
			outs, err = learn.ReadOutcomes(*dir)
		}
	default:
		r := *repo
		if r == "" {
			if _, err = loadCfg(); err != nil {
				return fmt.Errorf("%w (or give --ledger / --dir)", err)
			}
			if r = c.LedgerRepo(); r == "" {
				return fmt.Errorf("%s: ledger.repo is not set: give --ledger or --dir", *cfgPath)
			}
		} else if _, serr := os.Stat(r); serr == nil { // a local path; otherwise owner/repo
			r, _ = filepath.Abs(r)
		}
		outs, err = ledger.New(ledgerForge(r), r).Outcomes(context.Background(), "", "", 0)
	}
	if err != nil {
		return err
	}
	policy := knowledge.DefaultPolicy
	if c != nil {
		policy = c.KnowledgePolicy() // knowledge_policy; the defaults without it (and with --rules alone)
	}
	rep := knowledge.Stats(set, outs, policy, now)
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	printKnowledgeStats(out, rep)
	return nil
}

func printKnowledgeStats(out io.Writer, r knowledge.StatsReport) {
	p := r.Policy
	fmt.Fprintf(out, "knowledge stats at %s: %d outcomes (%d with an entry, %d without, %d mitigation track and %d shared diagnoses not counted)\n",
		r.At.UTC().Format(time.RFC3339), r.Totals.Outcomes, r.Totals.Attributed, r.Totals.Unattributed, r.Totals.Mitigation, r.Totals.Shared)
	fmt.Fprintf(out, "cure = resolved + verified cause + cure != rollout; SHADOW = shadow verdicts right/wrong against the verified cause (not the model), STREAK = consecutive right\n")
	fmt.Fprintf(out, "RULE = %s: active %d failure -> shadow, %d of the last %d -> demoted; shadow %d consecutive right -> active. Informational only, nothing is applied\n\n",
		p.Ref(), p.ShadowFailures, p.DemoteFailures, p.Window, p.PromoteConsecutive)
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "KIND\tENTRY\tSTATUS\tHITS\tVERIFIED\tCURES\tROLLOUT\tFAILS\tLAST\tSHADOW\tSTREAK\tRULE")
	for _, e := range r.Entries {
		kind, status := e.Kind, e.Status
		if !e.InSet {
			kind, status = "-", "not-in-set"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d/%d\t%d/%d\t%d\t%s\n", kind, e.Ref, status, e.Hits, e.Verifications,
			e.VerifiedCures, e.RolloutOnly, e.Failures, e.Last.Failures, e.Last.Verifications, e.ShadowCorrect, e.ShadowWrong,
			e.ShadowStreak, e.RuleStatus)
	}
	tw.Flush()
	if len(r.Unattributed) == 0 {
		return
	}
	fmt.Fprintln(out, "\nunattributed (no entry: before contract 1.3, or no entry applies)")
	tw = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "BY\tCATEGORY\tOUTCOMES\tVERIFIED\tCURES\tROLLOUT\tFAILS\tCANDIDATES")
	for _, u := range r.Unattributed {
		cands := strings.Join(u.Candidates, ",")
		if cands == "" {
			cands = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%s\n", dash(u.By), dash(u.Category), u.Outcomes, u.Verifications,
			u.VerifiedCures, u.RolloutOnly, u.Failures, cands)
	}
	tw.Flush()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
