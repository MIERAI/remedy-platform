package main

// remedy knowledge screen: the thymus screen of candidate rule files (architecture v2 A4, design §7.6). Offline: each
// candidate is tried on the ledger's past incidents and cases and on the corpus directories; the result goes into the
// candidate's envelope (screening + a history line), status shadow when it passes, demoted when it fails. A candidate
// never becomes active here: that takes consecutive correct shadow verdicts and a merged status PR.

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

	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/knowledge"
	"github.com/MIERAI/remedy-platform/internal/learn"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/server"
)

func runKnowledgeScreen(out io.Writer, args []string, now time.Time) error {
	const usage = "usage: remedy knowledge screen (--ledger REPO | --dir DIR) [--corpus dir[,dir…]] [--config remedy.yaml | --rules dir[,dir…]] [--dry-run] [--json] CANDIDATE.yaml…"
	fs := flag.NewFlagSet("knowledge screen", flag.ContinueOnError)
	cfgPath := fs.String("config", "remedy.yaml", "配置文件(knowledge_policy 阈值; rules 用于判断案例期望的类别; 没给 --ledger/--dir 时用 ledger.repo)")
	rules := fs.String("rules", "", "不读配置: 这些规则目录(逗号分隔)给出案例期望的类别; 阈值用默认值")
	repo := fs.String("ledger", "", "数据仓库(绝对路径 = 本地 git, owner/repo = GitHub; 读默认分支上的 outcomes/ 和 cases/)")
	dir := fs.String("dir", "", "数据仓库布局的普通目录(<目录>/outcomes/…, <目录>/cases/…)")
	corpus := fs.String("corpus", "testdata/cases", "相近、对照和正常案例目录(逗号分隔; 默认目录不存在时跳过)")
	dry := fs.Bool("dry-run", false, "只打印结果, 不写回候选文件")
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 || (*repo != "" && *dir != "") {
		return errors.New(usage)
	}
	corpusSet := false
	fs.Visit(func(f *flag.Flag) { corpusSet = corpusSet || f.Name == "corpus" })

	policy := knowledge.DefaultPolicy
	var c *server.Config
	var known *knowledge.Set
	var err error
	if *rules != "" {
		known, err = server.LoadKnowledge(strings.Split(*rules, ","), "", "")
	} else if c, err = server.LoadConfig(*cfgPath); err == nil {
		policy = c.KnowledgePolicy()
		known, err = c.Knowledge()
	}
	if err != nil {
		return err
	}
	categoryOf := func(id string) string { // the category a corpus case's expected rule concludes
		if e, ok := known.Get(id); ok && e.Kind == knowledge.KindRule {
			return e.Family
		}
		return ""
	}
	ctx := context.Background()
	data, err := screenData(ctx, *repo, *dir, c, *cfgPath)
	if err != nil {
		return err
	}
	var extra []knowledge.ScreenCase
	for _, d := range strings.Split(*corpus, ",") {
		if d = strings.TrimSpace(d); d == "" {
			continue
		}
		if _, serr := os.Stat(d); serr != nil && !corpusSet {
			continue
		}
		cs, err := diagnose.LoadCases(d)
		if err != nil {
			return err
		}
		for _, cc := range cs {
			if truth, ok := knowledge.CorpusTruth(cc, categoryOf); ok {
				extra = append(extra, knowledge.CaseScreen(cc, knowledge.CaseCorpus, truth))
			}
		}
	}
	var results []knowledge.ScreenResult
	failed := 0
	for _, path := range fs.Args() {
		res, err := screenFile(ctx, path, data, extra, categoryOf, policy, now, *dry)
		if err != nil {
			return err
		}
		if !res.Pass {
			failed++
		}
		results = append(results, res)
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(results); err != nil {
			return err
		}
	} else {
		printScreen(out, results, policy, *dry)
	}
	if failed > 0 {
		return fmt.Errorf("knowledge screen: %d of %d candidates rejected", failed, len(results))
	}
	return nil
}

// screenData: the ledger's outcomes and cases.
func screenData(ctx context.Context, repo, dir string, c *server.Config, cfgPath string) (*learn.Data, error) {
	if dir != "" {
		outs, err := learn.ReadOutcomes(dir)
		if err != nil {
			return nil, err
		}
		cases, err := learn.ReadCases(dir)
		return &learn.Data{Outcomes: outs, Cases: cases}, err
	}
	if repo == "" {
		if c == nil {
			return nil, errors.New("knowledge screen: give --ledger or --dir")
		}
		if repo = c.LedgerRepo(); repo == "" {
			return nil, fmt.Errorf("%s: ledger.repo is not set: give --ledger or --dir", cfgPath)
		}
	} else if _, err := os.Stat(repo); err == nil {
		repo, _ = filepath.Abs(repo)
	}
	return learn.LoadFromForge(ctx, ledgerForge(repo), repo)
}

// screenFile: screen one candidate file and, unless dry, write the result into its envelope.
func screenFile(ctx context.Context, path string, data *learn.Data, extra []knowledge.ScreenCase, categoryOf func(string) string,
	p knowledge.Policy, now time.Time, dry bool) (knowledge.ScreenResult, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return knowledge.ScreenResult{}, err
	}
	rs, err := rule.Parse(raw, path)
	if err != nil {
		return knowledge.ScreenResult{}, err
	}
	if len(rs) != 1 {
		return knowledge.ScreenResult{}, fmt.Errorf("%s: %d rules: a candidate file holds one rule", path, len(rs))
	}
	r := rs[0]
	env := r.Knowledge
	switch {
	case env == nil:
		return knowledge.ScreenResult{}, fmt.Errorf("%s: no knowledge envelope: a candidate carries one (provenance.incidents)", path)
	case env.Status == knowledge.StatusActive:
		return knowledge.ScreenResult{}, fmt.Errorf("%s: status active: only a shadow or demoted candidate is screened", path)
	}
	cases, sigs := knowledge.LedgerScreen(data.Outcomes, data.Cases, r, env.Provenance.Incidents, categoryOf)
	res := knowledge.Screen(ctx, knowledge.ScreenInput{Rule: r, Envelope: *env, Outcomes: data.Outcomes, Signatures: sigs,
		Cases: append(cases, extra...), Policy: p})
	if dry {
		return res, nil
	}
	e := *env
	knowledge.ApplyScreen(&e, res, now)
	b, err := knowledge.WithEnvelope(raw, e, path)
	if err != nil {
		return res, err
	}
	return res, os.WriteFile(path, b, 0o644)
}

func printScreen(out io.Writer, rs []knowledge.ScreenResult, p knowledge.Policy, dry bool) {
	fmt.Fprintf(out, "knowledge screen (%s): ≥%d verified cases, ≥%d distinct signatures, ≤%d false fires\n",
		p.Ref(), p.MinVerifiedCases, p.DistinctSignatures, p.MaxFalseFires)
	for _, r := range rs {
		verdict := "PASS → shadow"
		if !r.Pass {
			verdict = "FAIL → demoted"
		}
		if dry {
			verdict += " (dry run, not written)"
		}
		fmt.Fprintf(out, "\n%s  %s\n  verified cases %d %v, signatures %d, screened %d cases (%d not evaluable), false fires %d, corpus %s\n",
			r.Entry, verdict, len(r.VerifiedCases), r.VerifiedCases, r.Signatures, r.Cases, len(r.Unevaluated), len(r.WrongFires), r.Corpus)
		for _, why := range r.Reasons {
			fmt.Fprintln(out, "  -", why)
		}
	}
}
