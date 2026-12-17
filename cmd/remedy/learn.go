package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/knowledge"
	"github.com/MIERAI/remedy-platform/internal/learn"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/server"
)

func init() {
	register("learn", "经验迁移(M4): AI 确认正确 ≥3 次且无规则覆盖的类别 → 起草规则、机械验证、在 ledger 仓库开 PR(--ledger REPO --rules DIR); --verified-only: 产出影子知识条目, 过胸腺筛选才开 PR, 列出被拒的和原因", runLearn)
}

func runLearn(args []string) error {
	fs := flag.NewFlagSet("learn", flag.ContinueOnError)
	ledgerRepo := fs.String("ledger", "", "ledger 数据仓库(本地 git 仓库路径; 通过 localgit forge 读写)")
	rules := fs.String("rules", "rules", "现有规则目录(覆盖检查)")
	home, _ := os.UserHomeDir()
	dataset := fs.String("dataset", filepath.Join(home, "workspace/sre/dataset/incidents"), "故障集目录(规则证据在 bundle 上求值; 只读取 INC-1*)")
	model := fs.String("model", "claude-opus-5-5", "起草规则的强模型 id")
	budget := fs.Float64("budget", 3, "费用上限(USD)")
	minCases := fs.Int("min-cases", 0, "至少几个确认正确的 AI 案例(0 = 3; 加 --verified-only 时 = knowledge_policy 的 candidate.min_verified_cases)")
	verifiedOnly := fs.Bool("verified-only", false, "只算修复确实去掉了原因的案例(已修好且原因检查成立; 只是告警消失或换 pod 后好的不算); 产出影子知识条目, 过胸腺筛选才开 PR; 覆盖检查改为看现有规则是否真的在这些案例上下了同一结论")
	cfgPath := fs.String("config", "", "配置文件(只读 knowledge_policy 阈值和规则类别; 空 = 默认阈值)")
	corpus := fs.String("corpus", "testdata/cases", "筛选用的相近、对照和正常案例目录(逗号分隔; 默认目录不存在时跳过)")
	timeout := fs.Duration("timeout", 15*time.Minute, "每次模型调用的超时")
	effort := fs.String("effort", "medium", "模型推理强度(claude --effort; 空 = CLI 默认)")
	perCat := fs.Float64("category-budget", 1, "每个类别的费用上限(USD)")
	out := fs.String("out", "", "把 PR 说明和规则另存到这个目录(可选)")
	noLabel := fs.Bool("without-human-label", false, "(要配 --verified-only) 没有人工标注的案例也算: 只以平台验证的「修好且原因确已去掉」为准; 标成 incorrect 的永远不算")
	admit := fs.String("admit-data-class", "", "(要配 --evidence symptom) 除了故障包的数据规则, 还接受这些数据分类的案例(逗号分隔: synthetic / personal / production; 看平台存案例时写的 remedy.data_class); 空 = 只按原来的数据规则")
	evidence := fs.String("evidence", "", "规则证据的来源: 空 = bundle(在 --dataset 的故障包上求值); symptom = 只用平台写在症状上的事实(remedy_* 标签), 在 ledger 里案例的症状上离线验证, 不读故障包")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ledgerRepo == "" {
		return errors.New("usage: remedy learn --ledger REPO [--rules DIR] [--dataset DIR]")
	}
	repo, err := filepath.Abs(*ledgerRepo)
	if err != nil {
		return err
	}
	set, err := rule.NewSet(nil)
	if err != nil {
		return err
	}
	if st, err := os.Stat(*rules); err == nil && st.IsDir() {
		if set, err = rule.LoadDir(*rules); err != nil {
			return err
		}
	}
	ctx := context.Background()
	forge := localgit.New()
	data, err := learn.LoadFromForge(ctx, forge, repo)
	if err != nil {
		return err
	}
	cfg := ai.ClaudeConfig(*model)
	cfg.Budget = *budget
	cfg.Timeout = *timeout
	if *effort != "" {
		// Bounded reasoning: unbounded drafting once spent $2.6 on two calls for one category.
		cfg.Command = append(cfg.Command, "--effort", *effort)
	}
	m, err := ai.NewCommandModel(cfg)
	if err != nil {
		return err
	}
	defer m.Close()
	lc := learn.Config{
		Data: data, Rules: set, Dataset: *dataset, Model: m, MinCases: *minCases, VerifiedOnly: *verifiedOnly, CategoryBudget: *perCat, Evidence: *evidence, WithoutHumanLabel: *noLabel, AdmitDataClasses: learnList(*admit),
		Proposer: learn.ForgeProposer{Forge: forge, Repo: repo}, Log: os.Stdout,
	}
	if *verifiedOnly {
		if lc.Policy, lc.ScreenCorpus, err = learnScreenInputs(*cfgPath, *corpus, set); err != nil {
			return err
		}
	}
	props, notes, err := learn.Run(ctx, lc)
	for _, n := range notes {
		fmt.Println("·", n)
	}
	for _, p := range props {
		fmt.Printf("\n#### 类别 %s（来源案例 %s）：", p.Category, strings.Join(p.Cases, ", "))
		if p.GaveUp {
			fmt.Printf("模型放弃起草（第 %d 稿），继续走 AI，不开 PR\n", p.Attempts)
			for _, pr := range p.Problems {
				fmt.Println("  -", pr)
			}
			continue
		}
		if p.Rejected {
			fmt.Printf("通过验证但未通过胸腺筛选，不写入、不开 PR\n")
			for _, why := range p.Screen.Reasons {
				fmt.Println("  -", why)
			}
			continue
		}
		if !p.Valid {
			fmt.Printf("起草 %d 次仍未通过验证，不开 PR\n", p.Attempts)
			for _, pr := range p.Problems {
				fmt.Println("  -", pr)
			}
			continue
		}
		fmt.Printf("通过验证，PR 已开（分支 %s，状态 %s，不会自动合并）\n\n", p.Branch, p.PR.State)
		fmt.Println("```yaml\n" + p.YAML + "```\n")
		fmt.Println(p.PRBody)
		if *out != "" {
			if err := os.MkdirAll(*out, 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(*out, p.Rule.ID+".yaml"), []byte(p.YAML), 0o644); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(*out, p.Rule.ID+".pr.md"), []byte(p.PRBody), 0o644); err != nil {
				return err
			}
		}
	}
	fmt.Printf("\n模型费用 $%.3f\n", m.Spent())
	return err
}

// learnScreenInputs: the knowledge policy (the config's knowledge_policy, else the defaults) and the corpus cases the
// thymus screen uses, with the truths their expectations give (the expected rule's category from set).
func learnScreenInputs(cfgPath, corpus string, set *rule.Set) (knowledge.Policy, []knowledge.ScreenCase, error) {
	p := knowledge.DefaultPolicy
	if cfgPath != "" {
		c, err := server.LoadConfig(cfgPath)
		if err != nil {
			return p, nil, err
		}
		p = c.KnowledgePolicy()
	}
	categoryOf := func(id string) string {
		for _, r := range set.Rules {
			if r.ID == id {
				return r.Category
			}
		}
		return ""
	}
	var out []knowledge.ScreenCase
	for _, d := range strings.Split(corpus, ",") {
		if d = strings.TrimSpace(d); d == "" {
			continue
		}
		if _, err := os.Stat(d); err != nil && d == "testdata/cases" {
			continue // the default, not present here
		}
		cs, err := diagnose.LoadCases(d)
		if err != nil {
			return p, nil, err
		}
		for _, c := range cs {
			if truth, ok := knowledge.CorpusTruth(c, categoryOf); ok {
				out = append(out, knowledge.CaseScreen(c, knowledge.CaseCorpus, truth))
			}
		}
	}
	return p, out, nil
}

// learnList: a comma-separated flag value, trimmed, empty items dropped (nil when empty).
func learnList(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}
