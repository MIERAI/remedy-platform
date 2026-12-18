package main

// remedy knowledge list: the knowledge entries (architecture v2 A4, step 1, design §7.6) — every rule, differential
// tree and look-alike checklist group as an entry with its kind, status, version, provenance and source, then the
// counts per kind and status. Read-only.

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/MIERAI/remedy-platform/internal/knowledge"
	"github.com/MIERAI/remedy-platform/internal/server"
)

func init() {
	register("knowledge", "知识库: list [--config remedy.yaml | --rules 目录,…](每个条目的种类、状态、版本、来源，以及按种类和状态的计数); stats --ledger 仓库 | --dir 目录 [--json](每个条目的命中、验证、真修好、失败、影子判对判错和策略会给的状态，只读); screen 候选文件…(胸腺筛选：已验证案例数、特征签名、在过去正确诊断的事件和相近/对照案例上不误报；结果写进候选的信封); apply (--ledger 仓库 | --dir 目录) [--pr](把 stats 的策略状态写进数据仓库 rules/ 里条目的信封: 默认只打印计划, --pr 每个条目开一个状态 PR, 永不合并); retest (--ledger 仓库 | --dir 目录) [--pr](knowledge_policy.dormant: 已降级(休眠)的规则在最近的已验证案例上重放, 现行规则错过而它会判对 → 唤醒为影子, --pr 开状态 PR)", func(args []string) error {
		return runKnowledge(os.Stdout, args)
	})
}

func runKnowledge(out io.Writer, args []string) error {
	const usage = "usage: remedy knowledge list [--config remedy.yaml | --rules dir[,dir…]] | stats (--ledger REPO | --dir DIR) [--json] | screen (--ledger REPO | --dir DIR) [--corpus DIRS] [--dry-run] CANDIDATE.yaml… | apply (--ledger REPO | --dir DIR) [--repo REPO] [--only IDS] [--pr] [--json] | retest (--ledger REPO | --dir DIR) [--repo REPO] [--recent N] [--pr] [--json]"
	if len(args) > 0 && args[0] == "stats" {
		return runKnowledgeStats(out, args[1:], time.Now())
	}
	if len(args) > 0 && args[0] == "apply" {
		return runKnowledgeApply(out, args[1:], time.Now())
	}
	if len(args) > 0 && args[0] == "retest" {
		return runKnowledgeRetest(out, args[1:], time.Now())
	}
	if len(args) > 0 && args[0] == "screen" {
		return runKnowledgeScreen(out, args[1:], time.Now())
	}
	if len(args) == 0 || args[0] != "list" {
		return errors.New(usage)
	}
	fs := flag.NewFlagSet("knowledge list", flag.ContinueOnError)
	cfg := fs.String("config", "remedy.yaml", "配置文件(rules、differential.trees、domain.checklist)")
	rules := fs.String("rules", "", "不读配置: 这些规则目录(逗号分隔) + 内置的判断树和相近故障清单")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New(usage)
	}
	var set *knowledge.Set
	var err error
	if *rules != "" {
		set, err = server.LoadKnowledge(strings.Split(*rules, ","), "", "")
	} else {
		var c *server.Config
		if c, err = server.LoadConfig(*cfg); err != nil {
			return err
		}
		set, err = c.Knowledge()
	}
	if err != nil {
		return err
	}
	printKnowledge(out, set)
	return nil
}

func printKnowledge(out io.Writer, set *knowledge.Set) {
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "KIND\tID\tSTATUS\tVERSION\tPROVENANCE\tFAMILY\tSOURCE")
	for _, e := range set.Entries {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%s\n", e.Kind, e.ID, e.Status, e.Version, e.Provenance.By, e.Family, e.Source)
	}
	tw.Flush()
	fmt.Fprintln(out)
	counts := set.Counts()
	tw = tabwriter.NewWriter(out, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintf(tw, "kind\t%s\ttotal\t\n", strings.Join(knowledge.Statuses, "\t"))
	sum := map[string]int{}
	total := 0
	for _, k := range knowledge.Kinds {
		row, n := []string{k}, 0
		for _, s := range knowledge.Statuses {
			row = append(row, fmt.Sprint(counts[k][s]))
			n += counts[k][s]
			sum[s] += counts[k][s]
		}
		total += n
		fmt.Fprintf(tw, "%s\t%d\t\n", strings.Join(row, "\t"), n)
	}
	row := []string{"total"}
	for _, s := range knowledge.Statuses {
		row = append(row, fmt.Sprint(sum[s]))
	}
	fmt.Fprintf(tw, "%s\t%d\t\n", strings.Join(row, "\t"), total)
	tw.Flush()
}
