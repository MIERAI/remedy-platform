package main

// remedy capture: api-factory's error captures (internal/source/capture) — scan a capture directory
// into symptoms, answer capture queries, and run scan → rule diagnosis → proposal (one PR per proposal)
// for local use until the live loop (runtime workstream) takes over.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/fixer"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
	"github.com/MIERAI/remedy-platform/internal/rule"
	capsrc "github.com/MIERAI/remedy-platform/internal/source/capture"
	"github.com/MIERAI/remedy-platform/internal/store"
)

func init() {
	register("capture", "api-factory 的错误记录: scan|query|propose", func(args []string) error {
		return runCapture(context.Background(), os.Stdout, os.Stderr, args)
	})
}

const captureUsage = `usage:
  remedy capture scan    --dir DIR [--repo REPO]          症状(symptom/v1,一行一个)
  remedy capture query   --dir DIR [--at RFC3339] QUERY   例: capture:count:jobs.get-job-summary:7d:output-violation
  remedy capture propose --dir DIR --repo REPO [--rules rules] [--plugins DIR] [--db FILE]
                                                          扫描 → 规则诊断 → 提案(本地仓库的 PR)`

type sourceMap map[string]port.Source

func (m sourceMap) Get(name string) (port.Source, bool) { s, ok := m[name]; return s, ok }

func runCapture(ctx context.Context, out, summary io.Writer, args []string) error {
	if len(args) < 1 {
		return errors.New(captureUsage)
	}
	fs := flag.NewFlagSet("capture "+args[0], flag.ContinueOnError)
	dir := fs.String("dir", "", "记录的目录(FACTORY_CAPTURE_DIR)")
	repo := fs.String("repo", "", "修法去的仓库(本地仓库的绝对路径)")
	at := fs.String("at", "", "查询的时刻(RFC 3339;默认现在)")
	rules := fs.String("rules", "rules", "规则目录")
	plugins := fs.String("plugins", "", "修复插件的目录(remedy-fixer-*;默认 PATH)")
	db := fs.String("db", ":memory:", "进行中的状态(SQLite)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *dir == "" {
		return errors.New(captureUsage)
	}
	src := capsrc.New(*dir)
	src.Repo = *repo
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	switch args[0] {
	case "scan":
		syms, err := src.Scan(ctx)
		if err != nil {
			return err
		}
		for _, s := range syms {
			if err := enc.Encode(s); err != nil {
				return err
			}
		}
		for f, why := range src.Skipped {
			fmt.Fprintf(summary, "跳过 %s: %s\n", f, why)
		}
		fmt.Fprintf(summary, "%d 个症状\n", len(syms))
		return nil
	case "query":
		if fs.NArg() != 1 {
			return errors.New(captureUsage)
		}
		q := port.Query{Source: capsrc.Name, Expr: fs.Arg(0)}
		if *at != "" {
			t, err := time.Parse(time.RFC3339, *at)
			if err != nil {
				return err
			}
			q.At = t
		}
		r, err := src.Query(ctx, q)
		if err != nil {
			return err
		}
		return enc.Encode(map[string]any{"value": r.Value, "text": r.Text})
	case "propose":
		if *repo == "" {
			return errors.New(captureUsage)
		}
		set, err := rule.LoadDir(*rules)
		if err != nil {
			return err
		}
		st, err := store.Open(ctx, *db)
		if err != nil {
			return err
		}
		defer st.Close()
		eng := &diagnose.Engine{Rules: set, Sources: sourceMap{capsrc.Name: src}}
		p := &propose.Proposer{Store: st, Forge: localgit.New(), Fixer: fixer.New(*plugins)}
		syms, err := src.Scan(ctx)
		if err != nil {
			return err
		}
		for _, s := range syms {
			d, err := eng.Diagnose(ctx, s)
			if err != nil {
				return fmt.Errorf("%s: %w", s.ID, err)
			}
			res, err := p.Handle(ctx, propose.Input{Incident: "inc-" + s.ID, Symptom: s, Diagnosis: d})
			if err != nil {
				return fmt.Errorf("%s: %w", s.ID, err)
			}
			if res.PR != nil {
				now := time.Now().UTC()
				if err := st.PutIncident(ctx, port.Incident{ID: "inc-" + s.ID, Symptom: s, State: "pr-open", Diagnosis: &d,
					Proposal: res.Proposal, PR: res.PR, CreatedAt: now, UpdatedAt: now}); err != nil {
					return err
				}
			}
			line := map[string]any{"symptom": s.ID, "fingerprint": s.Fingerprint, "action": res.Action, "reason": res.Reason}
			if res.PR != nil {
				line["branch"] = res.PR.Branch
			}
			if d.Conclusion != nil {
				line["rule"], line["category"], line["layer"] = d.Rule, d.Conclusion.Category, d.Conclusion.Layer
			} else {
				line["no_conclusion"] = d.Reason
			}
			if err := enc.Encode(line); err != nil {
				return err
			}
		}
		return nil
	}
	return errors.New(captureUsage)
}
