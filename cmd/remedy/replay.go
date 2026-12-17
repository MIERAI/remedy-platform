package main

// remedy replay: re-run the diagnosis and decision of recorded incidents (trace: in remedy.yaml) with no cluster, no
// Prometheus and no model, and compare with what was recorded (design §6.27). Exit 1 on any difference: the regression
// gate of every refactoring step.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/server"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

func init() {
	register("replay", "离线重放事件留痕(trace), 和当时的诊断/决定比较, 有差异退出码 1", func(args []string) error {
		return runReplay(context.Background(), os.Stdout, args)
	})
}

const replayUsage = `usage:
  remedy replay --trace FILE|DIR [--config remedy.yaml] [-v]
      FILE: 一个事件的 <incident>.jsonl; DIR: 目录里所有 *.jsonl
      用 remedy.yaml 里现在的规则 / 判断树 / 模型以外的设置重跑诊断和决定; 证据、模型回答、准确率闸门的回答都来自留痕
      有任何差异 → 退出码 1
  remedy replay --live-model (--trace FILE|DIR [--config remedy.yaml] [--scenario NAME] | --corpus DIR)
                [--model-config FILE] [--answer-unrecorded prometheus,kube,logs,pg] [--concurrency N] [--timeout 20m] [--out FILE]
      证据来自留痕, 提示词由现在的代码重新生成, 由配置的模型实时回答; 每次处理输出一行 JSON, 最后一行汇总写到 stderr
      --corpus DIR: DIR/<场景>/{traces|state/traces} + DIR/<场景>/remedy.yaml, 场景名 = 子目录名
      --model-config: 一个 remedy.yaml 形式的文件, 它的 ai 一节(model/command/system_flag/timeout/escalate)覆盖各场景的
      --answer-unrecorded: 留痕里没有的查询(模型新问的), 这些数据源改由场景 remedy.yaml 里配置的数据源回答;
          配置要指向证据的副本(TSDB 副本上的 Prometheus、读冻结快照的 kubectl/psql), 不要指向活的集群
          每行的 unrecorded_by_source / answered_by_source 按数据源计数`

// errReplayDiff: the replay found differences (exit 1 without another message).
var errReplayDiff = errors.New("重放结果和记录不一致")

func runReplay(ctx context.Context, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	tr := fs.String("trace", "", "留痕文件或目录")
	cfg := fs.String("config", "remedy.yaml", "remedy.yaml")
	verbose := fs.Bool("v", false, "也列出一致的事件")
	var lo liveOptions
	fs.BoolVar(&lo.on, "live-model", false, "用配置的模型实时回答(提示词由现在的代码从留痕的证据重新生成)")
	fs.StringVar(&lo.corpus, "corpus", "", "--live-model: 场景目录(每个子目录一个场景)")
	fs.StringVar(&lo.scenario, "scenario", "", "--live-model: 写进每行的场景名(--trace 时)")
	fs.StringVar(&lo.modelConfig, "model-config", "", "--live-model: 覆盖模型设置的 remedy.yaml(只读 ai 一节)")
	fs.IntVar(&lo.concurrency, "concurrency", 4, "--live-model: 同时重放的处理数")
	fs.DurationVar(&lo.timeout, "timeout", 20*time.Minute, "--live-model: 每次处理的上限")
	fs.StringVar(&lo.out, "out", "", "--live-model: JSONL 写到这个文件(默认 stdout)")
	answer := fs.String("answer-unrecorded", "", "--live-model: 留痕里没有的查询由配置的这些数据源回答(逗号分隔, 如 prometheus,kube,logs,pg)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if lo.on {
		lo.trace, lo.config = *tr, *cfg
		for _, s := range strings.Split(*answer, ",") {
			if s = strings.TrimSpace(s); s != "" {
				lo.answer = append(lo.answer, s)
			}
		}
		return runReplayLive(ctx, out, os.Stderr, lo)
	}
	if *tr == "" {
		return errors.New(replayUsage)
	}
	c, err := server.LoadConfig(*cfg)
	if err != nil {
		return err
	}
	attempts, err := trace.Load(*tr)
	if err != nil {
		return err
	}
	rs, err := server.Replay(ctx, c, attempts)
	if err != nil {
		return err
	}
	same, diff, skipped := 0, 0, 0
	for _, r := range rs {
		head := fmt.Sprintf("%s #%d", r.Incident, r.Attempt)
		switch {
		case r.Skipped != "":
			skipped++
			fmt.Fprintf(out, "%s  跳过: %s\n", head, r.Skipped)
			continue
		case len(r.Diffs) == 0:
			same++
			if *verbose {
				fmt.Fprintf(out, "%s  一致\n", head)
			}
		default:
			diff++
			fmt.Fprintf(out, "%s  不一致 (%d 处)\n", head, len(r.Diffs))
			for _, d := range r.Diffs {
				fmt.Fprintf(out, "    %s\n", d)
			}
		}
		if r.Config != "" && (len(r.Diffs) > 0 || *verbose) {
			fmt.Fprintf(out, "    注意: 记录时的配置(%s)和现在的不同\n", r.Config)
		}
		if len(r.Proposed) > 0 && (len(r.Diffs) > 0 || *verbose) {
			fmt.Fprintf(out, "    提案(只记录, 不重跑): %v\n", r.Proposed)
		}
	}
	fmt.Fprintf(out, "共 %d 次处理: 一致 %d, 不一致 %d, 跳过 %d\n", len(rs), same, diff, skipped)
	if diff > 0 {
		return errReplayDiff
	}
	return nil
}
