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
      有任何差异 → 退出码 1`

// errReplayDiff: the replay found differences (exit 1 without another message).
var errReplayDiff = errors.New("重放结果和记录不一致")

func runReplay(ctx context.Context, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	tr := fs.String("trace", "", "留痕文件或目录")
	cfg := fs.String("config", "remedy.yaml", "remedy.yaml")
	verbose := fs.Bool("v", false, "也列出一致的事件")
	if err := fs.Parse(args); err != nil {
		return err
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
