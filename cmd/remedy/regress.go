package main

// remedy regress: regression fixtures (design §6.10) — list, check (schema / label / secrets), label by hand, and
// sync human labels from the ledger onto pending fixtures.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ledger"
	"github.com/MIERAI/remedy-platform/internal/regress"
	"github.com/MIERAI/remedy-platform/internal/server"
)

func init() {
	register("regress", "回归 fixture: list|check|label|sync", func(args []string) error {
		return runRegress(context.Background(), os.Stdout, args)
	})
}

const regressUsage = `usage:
  remedy regress list  DIR                      fixture 一览(标注状态、来源、标准答案、当时的诊断)
  remedy regress check DIR                      检查格式 / 标注 / 有没有残留的密钥(有问题 → 退出码 1)
  remedy regress label --dir DIR --category C [--fix gitops/set-probe|none|rollback] [--outcome resolved|no-fix|report-only|mitigated]
                       [--accept a,b] [--by 名字] [--note 文字] <fixture id>
                                                人工标注(之后计分)
  remedy regress sync  --config remedy.yaml     把经验库里的人工标注(correct / incorrect + actual)同步到 pending 的 fixture`

func runRegress(ctx context.Context, out io.Writer, args []string) error {
	if len(args) < 1 {
		return errors.New(regressUsage)
	}
	fs := flag.NewFlagSet("regress "+args[0], flag.ContinueOnError)
	dir := fs.String("dir", "", "fixture 目录")
	cfg := fs.String("config", "remedy.yaml", "remedy.yaml(sync)")
	cat := fs.String("category", "", "标准答案的类别")
	fix := fs.String("fix", "", "期望的修法")
	outcome := fs.String("outcome", "", "期望的终态")
	accept := fs.String("accept", "", "也算对的类别(逗号分隔)")
	by := fs.String("by", os.Getenv("USER"), "标注人")
	note := fs.String("note", "", "说明")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	pos := fs.Args()
	if *dir == "" && len(pos) > 0 && args[0] != "label" {
		*dir = pos[0]
	}
	switch args[0] {
	case "list":
		if *dir == "" {
			return errors.New(regressUsage)
		}
		return regressList(out, *dir)
	case "check":
		if *dir == "" {
			return errors.New(regressUsage)
		}
		return regressCheck(out, *dir)
	case "label":
		if *dir == "" || len(pos) != 1 || *cat == "" {
			return errors.New(regressUsage)
		}
		e := regress.Expect{Category: *cat, Fix: *fix, Outcome: *outcome, Note: *note}
		if *accept != "" {
			e.Accept = strings.Split(*accept, ",")
		}
		f, err := regress.SetLabel(filepath.Join(*dir, pos[0]+".json"), e, *by, *note, time.Now())
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "%s: 标注为 %s(%s / %s), 来源 human\n", f.ID, e.Category, orDash(e.Fix), orDash(e.Outcome))
		return nil
	case "sync":
		return regressSync(ctx, out, *cfg)
	}
	return errors.New(regressUsage)
}

func regressList(out io.Writer, dir string) error {
	fs, err := regress.Load(dir)
	if err != nil {
		return err
	}
	n, pending := 0, 0
	for _, f := range fs {
		if !f.Regression() {
			continue
		}
		n++
		st, src, want := "pending-label", "-", "-"
		if f.Label != nil {
			st, src = f.Label.Status, orDash(f.Label.Source)
			if f.NeedsRecheck() {
				st = "needs-recheck" // verified-resolved on the symptom alone: not scored until a person labels it
			}
		}
		if f.Expect != nil {
			want = fmt.Sprintf("%s / %s / %s", f.Expect.Category, orDash(f.Expect.Fix), orDash(f.Expect.Outcome))
		}
		live := "-"
		if len(f.Incidents) > 0 && f.Incidents[0].Live != nil {
			l := f.Incidents[0].Live
			live = fmt.Sprintf("%s %s %s", orDash(l.Category), orDash(l.Fix), l.State)
		}
		if !f.Scored() {
			pending++
		}
		tsdb := "recorded"
		if f.TSDB != "" {
			tsdb = "tsdb"
		}
		fmt.Fprintf(out, "%-48s %-13s %-17s %-70s live: %s [%s, %s]\n", f.ID, st, src, want, live, f.DataClass, tsdb)
	}
	fmt.Fprintf(out, "%d 个回归 fixture, %d 个计分, %d 个等标注(不计分)\n", n, n-pending, pending)
	return nil
}

func regressCheck(out io.Writer, dir string) error {
	fs, err := regress.Load(dir)
	if err != nil {
		return err
	}
	bad := 0
	n := 0
	for _, f := range fs {
		if !f.Regression() {
			continue
		}
		n++
		if err := f.Validate(); err != nil {
			bad++
			fmt.Fprintf(out, "✗ %v\n", err)
		}
	}
	fmt.Fprintf(out, "%d 个回归 fixture, %d 个有问题\n", n, bad)
	if bad > 0 {
		return fmt.Errorf("%d fixtures failed the check", bad)
	}
	return nil
}

func regressSync(ctx context.Context, out io.Writer, cfgPath string) error {
	c, err := server.LoadConfig(cfgPath)
	if err != nil {
		return err
	}
	if c.Regression == nil {
		return fmt.Errorf("%s: no regression section", cfgPath)
	}
	repo := c.LedgerRepo()
	if repo == "" {
		return fmt.Errorf("%s: ledger.repo is not set", cfgPath)
	}
	dir := c.Path(c.Regression.Dir)
	fs, err := regress.Load(dir)
	if err != nil {
		return err
	}
	entries, err := ledger.New(ledgerForge(repo), repo).Entries(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	changed := 0
	for _, f := range fs {
		if !f.Regression() || f.Scored() {
			continue
		}
		e, ok := ledger.Find(entries, f.ID)
		if !ok || !e.Merged() {
			continue
		}
		wl := ""
		if len(f.Incidents) > 0 {
			wl = f.Incidents[0].Symptom.Target.Name
		}
		exp, lab, ok := regress.FromHuman(e.Outcome, wl, now)
		if !ok {
			continue
		}
		f.Expect, f.Label = exp, lab
		if _, err := regress.Write(dir, f); err != nil {
			return err
		}
		changed++
		fmt.Fprintf(out, "%s: %s → %s\n", f.ID, e.Outcome.Human, exp.Category)
	}
	fmt.Fprintf(out, "同步了 %d 个标注\n", changed)
	return nil
}
