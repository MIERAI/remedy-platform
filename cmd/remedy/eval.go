package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/eval"
	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

func init() {
	register("eval", "用合成故障集评测 AI 诊断(--dataset DIR [--model ID] [--limit N] [--budget USD]); --compare A.json B.json ... 对比多次运行", runEval)
}

func runEval(args []string) error {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	dataset := fs.String("dataset", "", "故障集目录(只读取 INC-1*.json)")
	model := fs.String("model", "claude-opus-5-5", "模型 id(固定写死, 通过 claude CLI 调用)")
	limit := fs.Int("limit", 0, "最多跑几道(0 = 全部)")
	only := fs.String("only", "", "只跑这些题(逗号分隔)")
	budget := fs.Float64("budget", 10, "本次运行的费用上限(USD), 超出前停止")
	parallel := fs.Int("parallel", 4, "并行数")
	out := fs.String("out", defaultEvalOut(), "结果目录(<timestamp>.json/.md);默认 $REMEDY_DATA/eval-results(私有数据仓库)")
	ledger := fs.String("ledger", "", "导出 case/v1 + outcome/v1 的目录(默认: 新建临时目录)")
	rules := fs.String("rules", "rules", "规则目录(不存在则用空规则集)")
	maxTurns := fs.Int("max-turns", 10, "每道题最多轮数")
	maxQueries := fs.Int("max-queries", 16, "每道题最多查询数")
	label := fs.String("label", "", "结果文件名后缀")
	hide := fs.Bool("hide-symptoms", false, "消融: 不给模型症状文字")
	modelCmd := fs.String("model-cmd", "", "改用自定义模型命令(按空白切分; 追加 --model ID, 系统提示用 --system; stdout 是纯文本回答, 不计费), 例: eval/ollama-model.py")
	triedFile := fs.String("tried", "", "第二轮模拟: YAML, 事件 id → 已经试过的修法列表(contract.PreviousFix)")
	samples := fs.Int("samples", 1, "每道题最多独立诊断几次, 多数一致才下结论(ai.Vote); 1 = 不投票")
	timeout := fs.Duration("timeout", 5*time.Minute, "每次模型调用的超时")
	compare := fs.Bool("compare", false, "对比模式: 参数是若干个结果 JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *compare {
		return runCompare(fs.Args(), *out)
	}
	if *dataset == "" {
		return errors.New("usage: remedy eval --dataset DIR [--model ID] [--limit N] [--budget USD]")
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
	cfg := ai.ClaudeConfig(*model)
	cfg.Budget = *budget
	if *modelCmd != "" {
		cfg = ai.ModelConfig{ID: *model, Command: append(strings.Fields(*modelCmd), "--model", *model), SystemFlag: "--system"}
	}
	cfg.Timeout = *timeout
	m, err := ai.NewCommandModel(cfg)
	if err != nil {
		return err
	}
	defer m.Close()
	if *ledger == "" {
		if *ledger, err = os.MkdirTemp("", "remedy-ledger-"); err != nil {
			return err
		}
	}
	var tried map[string][]contract.PreviousFix
	if *triedFile != "" {
		b, err := os.ReadFile(*triedFile)
		if err != nil {
			return err
		}
		if err := yaml.Unmarshal(b, &tried); err != nil {
			return fmt.Errorf("--tried %s: %w", *triedFile, err)
		}
	}
	var ids []string
	if *only != "" {
		ids = strings.Split(*only, ",")
	}
	ts := time.Now().UTC()
	res, err := eval.Run(context.Background(), eval.Config{
		Dataset: *dataset, Model: m, Rules: set, Limit: *limit, Only: ids, Budget: *budget, Parallel: *parallel,
		Tried: tried, Samples: *samples, LedgerDir: *ledger, MaxTurns: *maxTurns, MaxQueries: *maxQueries, HideSymptoms: *hide, Progress: os.Stderr,
	})
	if err != nil {
		return err
	}
	name := ts.Format("20060102-150405")
	if *label != "" {
		name += "-" + *label
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	js, _ := json.MarshalIndent(res, "", "  ")
	if err := os.WriteFile(filepath.Join(*out, name+".json"), append(js, '\n'), 0o644); err != nil {
		return err
	}
	md := eval.Markdown(res)
	if err := os.WriteFile(filepath.Join(*out, name+".md"), []byte(md), 0o644); err != nil {
		return err
	}
	s := eval.Summarize(res)
	fmt.Printf("结果: %s.{json,md}\nledger: %s\n准确率 %d/%d, 覆盖率 %d/%d, 精确率 %.0f%%, 费用 $%.3f (模型累计 $%.3f)\n",
		filepath.Join(*out, name), *ledger, s.Correct, s.N, s.Concluded, s.N, s.Precision*100, res.TotalCost, m.Spent())
	return nil
}

func runCompare(files []string, out string) error {
	if len(files) < 2 {
		return errors.New("usage: remedy eval --compare A.json B.json [more.json]")
	}
	var rs []*eval.Result
	var names []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var r eval.Result
		if err := json.Unmarshal(b, &r); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		rs = append(rs, &r)
		names = append(names, strings.TrimSuffix(filepath.Base(f), ".json"))
	}
	md := eval.Compare(rs, names)
	p := filepath.Join(out, "compare-"+time.Now().UTC().Format("20060102-150405")+".md")
	if err := os.WriteFile(p, []byte(md), 0o644); err != nil {
		return err
	}
	fmt.Print(md)
	fmt.Println("\n写入:", p)
	return nil
}

// defaultEvalOut: results contain local paths and dataset snapshots, so they live in the private data
// repo (design §7.2), never in the product repo.
func defaultEvalOut() string {
	if d := os.Getenv("REMEDY_DATA"); d != "" {
		return filepath.Join(d, "eval-results")
	}
	return "eval-results"
}
