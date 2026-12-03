package main

// remedy runbook: incidents of the same kind (category + workload, ≥ --min) → runbook drafts (design §6.12).
// Reads report directories and / or a state store; writes the drafts (--out) and / or opens / updates one PR per
// runbook (GitHub). Where a runbook goes: --repo for all of them, else the `runbook:` section of --config — by
// default the described workload's own repository, docs/runbooks/ (runbook.Routing). Deterministic except the
// optional summary (--model-cmd).

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/mail"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/forge/github"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/runbook"
	"github.com/MIERAI/remedy-platform/internal/store"
)

func init() {
	register("runbook", "同类事件(≥2) → runbook 草稿: --from 报告目录... [--store DB] [--out DIR] [--config remedy.yaml | --repo o/r] [--dir D]", func(args []string) error {
		return runRunbook(context.Background(), os.Stdout, args)
	})
}

const runbookUsage = `usage:
  remedy runbook --from <报告目录>[,…] [--store remedy.db] [--min 2] [--only <slug>]
                 [--out DIR] [--config remedy.yaml | --repo owner/name] [--dir docs/runbooks]
                 [--author "Name <email>" [--trailer T] [--footer F] [--https]] [--open]
                 [--model-cmd eval/ollama-model.py --model qwen3:8b]
  同一类别 + 同一 workload(去掉环境后缀)的事件 ≥ --min 个 → 一份 runbook 草稿(确定性生成)。
  --out: 写到目录。
  放在哪: 默认是被描述的 workload 自己的仓库的 docs/runbooks/ —— 在 --config 的 runbook.repos 里按应用
  (namespace 去掉环境后缀)指定 {app: 正则, repo: owner/name, dir: 可选}; --repo 对所有 runbook 强制一个仓库。
  找不到仓库的 runbook 只写 --out, 不开 PR。
  --open: 真的开 / 更新 PR(每个 runbook 一个, 分支 remedy/runbook-<slug>, 已有的 PR 更新而不是新开);
  不加 --open 时只打印每个 runbook 会去哪个仓库 / 路径。
  --model-cmd: 可选, 让(便宜的)模型写一段概要, 标明是模型写的。`

func runRunbook(ctx context.Context, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("runbook", flag.ContinueOnError)
	from := fs.String("from", "", "")
	dbPath := fs.String("store", "", "")
	min := fs.Int("min", runbook.DefaultMin, "")
	only := fs.String("only", "", "")
	outDir := fs.String("out", "", "")
	repo := fs.String("repo", "", "")
	dir := fs.String("dir", "", "")
	cfgPath := fs.String("config", "", "")
	openPRs := fs.Bool("open", false, "")
	author := fs.String("author", "", "")
	trailer := fs.String("trailer", "", "")
	footer := fs.String("footer", "", "")
	https := fs.Bool("https", false, "")
	modelCmd := fs.String("model-cmd", "", "")
	model := fs.String("model", "qwen3:8b", "")
	fs.Usage = func() { fmt.Fprintln(os.Stderr, runbookUsage) }
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *from == "" && *dbPath == "" {
		return errors.New(runbookUsage)
	}
	routing, err := loadRunbookRouting(*cfgPath)
	if err != nil {
		return err
	}
	var rs []runbook.Record
	if *from != "" {
		x, err := runbook.LoadReports(strings.Split(*from, ",")...)
		if err != nil {
			return err
		}
		rs = append(rs, x...)
	}
	if *dbPath != "" {
		st, err := store.Open(ctx, *dbPath)
		if err != nil {
			return err
		}
		defer st.Close()
		x, err := runbook.LoadStore(ctx, st)
		if err != nil {
			return err
		}
		rs = append(rs, x...)
	}
	var prose runbook.Prose
	if *modelCmd != "" {
		m, err := ai.NewCommandModel(ai.ModelConfig{ID: *model, Command: append(strings.Fields(*modelCmd), "--model", *model), SystemFlag: "--system", Timeout: 10 * time.Minute})
		if err != nil {
			return err
		}
		defer m.Close()
		prose = func(ctx context.Context, facts string) (string, string, error) {
			sys := i18n.T("runbook.prose-system") // the language hook: REMEDY_LANGUAGE
			txt, err := m.CompleteSystem(ctx, sys, facts)
			return txt, *model, err
		}
	}
	groups := runbook.Grouper{Min: *min}.Group(rs)
	sigs := make([]runbook.Signature, 0, len(groups))
	for s := range groups {
		sigs = append(sigs, s)
	}
	sort.Slice(sigs, func(i, j int) bool { return sigs[i].Slug() < sigs[j].Slug() })
	fmt.Fprintf(out, "%d 个事件，%d 组达到 %d 个\n", len(rs), len(sigs), *min)
	var gh *github.Forge
	if *openPRs {
		gh = github.New()
		if *author != "" {
			a, err := mail.ParseAddress(*author)
			if err != nil {
				return fmt.Errorf("--author: %w", err)
			}
			gh.AuthorName, gh.AuthorEmail = a.Name, a.Address
		}
		gh.Trailer, gh.HTTPS = *trailer, *https
	}
	for _, s := range sigs {
		if *only != "" && s.Slug() != *only {
			continue
		}
		d, err := runbook.Build(ctx, s, groups[s], prose)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "- %s：%d 个事件\n", d.Slug, len(d.Records))
		if *outDir != "" {
			p := filepath.Join(*outDir, d.Slug+".md")
			old, _ := os.ReadFile(p)
			if err := os.MkdirAll(*outDir, 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(p, []byte(runbook.Merge(string(old), d.Body)), 0o644); err != nil {
				return err
			}
			fmt.Fprintf(out, "  写入 %s\n", p)
		}
		target, tdir, ok := routing.Target(s, *repo, *dir)
		if !ok {
			fmt.Fprintf(out, "  没有目标仓库(应用 %q): 在 --config 的 runbook.repos 里指定, 或 --repo; 不开 PR\n", s.App)
			continue
		}
		if gh == nil {
			fmt.Fprintf(out, "  → %s %s/%s.md(加 --open 开 PR)\n", target, tdir, d.Slug)
			continue
		}
		pub := &runbook.Publisher{Forge: gh, Push: gh, Reader: gh, Repo: target, Dir: tdir, Footer: *footer}
		r, err := pub.Publish(ctx, d)
		if err != nil {
			return err
		}
		url := ""
		if r.PR != nil {
			url = r.PR.URL
		}
		fmt.Fprintf(out, "  %s %s %s\n", r.Action, r.Path, url)
	}
	return nil
}

// loadRunbookRouting: the `runbook:` section of a remedy.yaml ("" = none). Read on its own: the rest of the
// config (sources, forge, …) is not needed to draft runbooks.
func loadRunbookRouting(path string) (runbook.Routing, error) {
	var r runbook.Routing
	if path == "" {
		return r, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	var doc struct {
		Runbook runbook.Routing `yaml:"runbook"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return r, fmt.Errorf("%s: %w", path, err)
	}
	if err := doc.Runbook.Check(); err != nil {
		return r, fmt.Errorf("%s: %w", path, err)
	}
	return doc.Runbook, nil
}
