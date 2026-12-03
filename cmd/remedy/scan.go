package main

// remedy scan: the horizontal scan (design §6.9) by hand, read-only — from a resolved incident of the store, or
// from a fix given on the command line. Prints the report; never opens a PR or an incident.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/gitops"
	"github.com/MIERAI/remedy-platform/internal/scan"
	"github.com/MIERAI/remedy-platform/internal/server"
	"github.com/MIERAI/remedy-platform/internal/store"
)

func init() {
	register("scan", "横向扫描(只读, 只出报告): --config remedy.yaml --incident ID | --namespace --workload --repo --op ...", func(args []string) error {
		return runScan(context.Background(), os.Stdout, args)
	})
}

const scanUsage = `usage:
  remedy scan --config remedy.yaml --incident <事件>          从一个已修好的事件出发
  remedy scan --config remedy.yaml --repo R --namespace NS --workload W --category C --op set-probe|set-resources|set-replicas
              [--fields '{"limits.memory":"64Mi"}'] [--json]
  横向检查同一范围(horizontal_scan.scope)里其他 workload 有没有同样的缺陷; 只读, 不开 PR`

func runScan(ctx context.Context, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	cfgPath := fs.String("config", "remedy.yaml", "")
	incID := fs.String("incident", "", "")
	repo := fs.String("repo", "", "")
	ns := fs.String("namespace", "", "")
	wl := fs.String("workload", "", "")
	cat := fs.String("category", "", "")
	op := fs.String("op", "", "")
	fields := fs.String("fields", "", "")
	asJSON := fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := server.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	h := c.HorizontalScan
	if h == nil {
		h = &server.HorizontalScanConfig{}
	}
	srcs, _, err := c.BuildSources()
	if err != nil {
		return err
	}
	sc := &scan.Scanner{Forge: server.DefaultWiringForge(), Scope: h.Scope, NearLimit: h.NearLimit, Throttled: h.Throttled, Window: time.Duration(h.Window)}
	if h.Source != "" {
		sc.Source = srcs[h.Source]
	}
	if h.MemoryFloor != "" {
		sc.MemoryFloor, _ = gitops.MemBytes(h.MemoryFloor)
	}
	var t scan.Trigger
	if *incID != "" {
		if c.State == "" {
			return errors.New("config has no state (store)")
		}
		st, err := store.Open(ctx, filepath.Join(c.Path(c.State), "remedy.db"))
		if err != nil {
			return err
		}
		defer st.Close()
		inc, err := st.GetIncident(ctx, *incID)
		if err != nil || inc == nil || inc.Proposal == nil {
			return fmt.Errorf("incident %s: not found or no proposal (%v)", *incID, err)
		}
		t = scan.Trigger{Incident: inc.ID, Category: inc.Proposal.Category, Change: inc.Proposal.Change, Target: inc.Proposal.Target, At: time.Now()}
	} else {
		if *repo == "" || *ns == "" || *wl == "" || *op == "" {
			return errors.New(scanUsage)
		}
		f := contract.FixSpec{Plugin: "gitops", Op: *op}
		if *fields != "" {
			if err := json.Unmarshal([]byte(*fields), &f.Fields); err != nil {
				return fmt.Errorf("--fields: %w", err)
			}
		}
		r := *repo
		if !filepath.IsAbs(r) && (r[0] == '.' || !containsSlash(r)) {
			r, _ = filepath.Abs(r)
		}
		t = scan.Trigger{Incident: "(手动)", Category: *cat, Change: f, Target: contract.Target{Kind: "k8s-workload", Namespace: *ns, Name: *wl, Repo: r}, At: time.Now()}
	}
	rep, err := sc.Scan(ctx, t, nil)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	_, err = io.WriteString(out, rep.Markdown())
	return err
}

func containsSlash(s string) bool {
	for _, c := range s {
		if c == '/' {
			return true
		}
	}
	return false
}
