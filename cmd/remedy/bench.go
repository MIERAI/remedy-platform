package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/eval/modelbench"
)

func init() {
	register("bench", "测任意 OpenAI 兼容端点的首字延迟/生成速度/长输入/能否关思考/并发/提示缓存 (--url BASE --model ID [--key-env NAME]); key 只从环境变量读", runBench)
}

func runBench(args []string) error {
	d := modelbench.Defaults()
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	base := fs.String("url", "", "端点基地址: http://host:port 或 https://host/.../v1 (自动补 /v1/chat/completions)")
	model := fs.String("model", "", "模型 id")
	keyEnv := fs.String("key-env", "", "存放 API key 的环境变量的名字(不是 key 本身; 不填 = 不带认证)")
	long := fs.String("long", "2000,8000,20000", "长输入大小(tokens, 逗号分隔; 近似值, 表里报告真实 prompt_tokens); 空 = 跳过")
	repeats := fs.Int("repeats", d.Repeats, "每项测速重复几次")
	gen := fs.Int("gen-tokens", d.GenTokens, "短输入/长输出那一项的 max_tokens")
	conc := fs.String("concurrency", "1,2,4,8", "并发探测档位(最多 32)")
	cacheTok := fs.Int("cache-tokens", d.CacheTokens, "提示缓存探测的输入大小(0 = 跳过)")
	maxTok := fs.Int("max-tokens", d.MaxTokens, "整次运行的 token 硬上限(输入+输出)")
	maxReq := fs.Int("max-requests", d.MaxRequests, "整次运行的请求数硬上限")
	thinking := fs.String("thinking", "auto", "auto = 用探测到的关思考开关做测速; default = 不带任何开关")
	skip := fs.String("skip", "", "跳过这些部分(逗号分隔): speed,long,think,conc,cache")
	timeout := fs.Duration("timeout", 5*time.Minute, "单个请求超时")
	out := fs.String("out", "", "输出目录: 写 bench-<时间>.md 和 .json(不填只打印 Markdown)")
	asJSON := fs.Bool("json", false, "stdout 打印 JSON 而不是 Markdown")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *base == "" || *model == "" {
		return errors.New("usage: remedy bench --url BASE --model ID [--key-env NAME] [--long 2000,8000] [--max-tokens N]")
	}
	if *thinking != "auto" && *thinking != "default" {
		return errors.New("--thinking: auto or default")
	}
	sizes, err := parseInts(*long)
	if err != nil {
		return fmt.Errorf("--long: %w", err)
	}
	levels, err := parseInts(*conc)
	if err != nil {
		return fmt.Errorf("--concurrency: %w", err)
	}
	cfg := modelbench.Config{LongSizes: sizes, Repeats: *repeats, GenTokens: *gen, Concurrency: levels, CacheTokens: *cacheTok,
		MaxTokens: *maxTok, MaxRequests: *maxReq, Thinking: *thinking, Skip: map[string]bool{}}
	for _, s := range strings.Split(*skip, ",") {
		if s = strings.TrimSpace(s); s != "" {
			cfg.Skip[s] = true
		}
	}
	if len(sizes) == 0 {
		cfg.Skip["long"] = true
	}
	if len(levels) == 0 {
		cfg.Skip["conc"] = true
	}
	c, err := modelbench.NewClient(*base, *model, *keyEnv, os.Getenv, *timeout)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	rep := modelbench.Run(ctx, c, cfg)
	js, err := rep.JSON()
	if err != nil {
		return err
	}
	md := rep.Markdown()
	if *out != "" {
		if err := os.MkdirAll(*out, 0o755); err != nil {
			return err
		}
		stem := filepath.Join(*out, "bench-"+rep.Started.Format("20060102-150405"))
		if err := os.WriteFile(stem+".md", []byte(md), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(stem+".json", append(js, '\n'), 0o644); err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "已写入", stem+".md/.json")
	}
	if *asJSON {
		fmt.Println(string(js))
	} else {
		fmt.Print(md)
	}
	fmt.Fprintf(os.Stderr, "总用量: %d 个请求, 约 %d tokens (上限 %d)\n", rep.Requests, rep.TotalTokens, rep.TokenCap)
	return nil
}

func parseInts(s string) ([]int, error) {
	var out []int
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("bad number %q", p)
		}
		out = append(out, n)
	}
	return out, nil
}
