package main

// remedy obsgap: the SLI-gap check (design §6.11) by hand, read-only — over reports already written (any
// instance, including old ones without .incident.json), against the definitions in a local directory.
// Prints each verdict and the distinct gaps; --write puts <incident>.obsgap.md / .json next to each report.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/obsgap"
	"github.com/MIERAI/remedy-platform/internal/runbook"
	"github.com/MIERAI/remedy-platform/internal/server"
)

func init() {
	register("obsgap", "SLI 缺失是哪一边的问题(只读): --config remedy.yaml [--defs DIR] [--write] <报告目录>...", func(args []string) error {
		return runObsGap(context.Background(), os.Stdout, args)
	})
}

const obsgapUsage = `usage:
  remedy obsgap --config remedy.yaml [--defs DIR] [--write] [--json] <报告目录或文件>...
  对报告里的 SLI 缺失事件(SLOMetricAbsent / sli-absent)按告警开始的时刻跑确定性检查:
  告警 / SLO 定义一侧, 还是应用一侧; 定义一侧给出对定义的修改。只读, 不开 PR。
  config 需要 observability_gap(source, callers…); --defs 覆盖 definitions(本地目录, 例如某个提交的检出)。`

func runObsGap(ctx context.Context, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("obsgap", flag.ContinueOnError)
	cfgPath := fs.String("config", "remedy.yaml", "")
	defsDir := fs.String("defs", "", "")
	write := fs.Bool("write", false, "")
	asJSON := fs.Bool("json", false, "")
	fs.Usage = func() { fmt.Fprintln(os.Stderr, obsgapUsage) }
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New(obsgapUsage)
	}
	c, err := server.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	if c.ObsGap == nil {
		return errors.New("config has no observability_gap section")
	}
	if *defsDir != "" {
		c.ObsGap.Definitions.Repo, c.ObsGap.Definitions.Dir = "", *defsDir
	}
	_, proms, err := c.BuildSources()
	if err != nil {
		return err
	}
	var f = server.DefaultWiringForge()
	h, err := c.BuildObsGap(proms, f)
	if err != nil {
		return err
	}
	rs, err := runbook.LoadReports(fs.Args()...)
	if err != nil {
		return err
	}
	gaps := map[string][]string{}
	var all []obsgap.Gap
	for _, r := range rs {
		if !server.IsSLIAbsent(r.Incident.Symptom) {
			continue
		}
		g, err := h.Check(ctx, r.Incident.Symptom)
		if err != nil {
			fmt.Fprintf(out, "%s: %v\n", r.Incident.ID, err)
			continue
		}
		all = append(all, g)
		gaps[g.Key] = append(gaps[g.Key], r.Incident.ID)
		md := "# SLI 缺失的检查 " + r.Incident.ID + "\n\n"
		if d := r.Incident.Diagnosis; d != nil && d.Conclusion != nil {
			md += fmt.Sprintf("诊断的结论是 `%s`；下面是平台自己的确定性检查，不依赖那个结论。\n\n", d.Conclusion.Category)
		}
		md += g.Markdown()
		if *write && r.Report != "" {
			base := strings.TrimSuffix(r.Report, ".md")
			if err := os.WriteFile(base+".obsgap.md", []byte(md), 0o644); err != nil {
				return err
			}
			b, _ := json.MarshalIndent(g, "", "  ")
			if err := os.WriteFile(base+".obsgap.json", append(b, '\n'), 0o644); err != nil {
				return err
			}
		}
		if !*asJSON {
			fmt.Fprintln(out, md)
		}
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(all)
	}
	keys := make([]string, 0, len(gaps))
	for k := range gaps {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(out, "## 不同的缺口：%d 个\n\n", len(keys))
	for _, k := range keys {
		fmt.Fprintf(out, "- `%s`：%s\n", k, strings.Join(gaps[k], ", "))
	}
	return nil
}
