package obsgap

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Plugin: the fixer plugin that lands definition changes (cmd/remedy-fixer-slo-platform).
const Plugin = "slo-platform"

// Ops of the plugin.
const (
	OpRetireSLO       = "retire-slo"           // Fields: slos []string
	OpSetEnvironments = "set-slo-environments" // Fields: slos []string, environments []string
	OpSetMatcher      = "set-slo-matcher"      // Fields: slo, label, from, to
)

// AbsentAlert: the alert slo-platform (Pyrra) raises when an SLI has no data.
const AbsentAlert = "SLOMetricAbsent"

// Gap: one distinct gap — what is wrong, which side, and (alert side) the change to the definitions.
// Several incidents (environments, the latency and the availability SLO of one route) map to one Key.
type Gap struct {
	Key     string   `json:"key"`
	Verdict Verdict  `json:"verdict"`
	App     string   `json:"app,omitempty"`
	File    string   `json:"file,omitempty"` // the app.yaml, relative to the definitions repo
	SLOs    []string `json:"slos,omitempty"` // SLO names (without the app prefix) the change touches
	// Envs: idle_target — every environment of those SLOs checked: idle | busy | unknown.
	Envs   map[string]string    `json:"envs,omitempty"`
	Fix    *contract.FixSpec    `json:"fix,omitempty"`
	Verify *contract.VerifySpec `json:"verify,omitempty"`
	// Fixed: the definitions no longer have what the verdict is about (someone already changed them).
	Fixed string `json:"fixed,omitempty"`
	// ReportOnly: why no change is proposed (app side, undetermined, ...). Empty with Fix set = a PR may follow.
	ReportOnly string              `json:"report_only,omitempty"`
	Evidence   []contract.Evidence `json:"evidence,omitempty"` // extra: the per-environment checks
}

// Planner turns a verdict into a gap against the definitions.
type Planner struct {
	C    *Classifier
	Defs *Defs
	// Within / Hold: the verify spec of a definition change (defaults 3d / 1h: Pyrra drops the alert
	// once Argo CD has synced the change).
	Within, Hold string
}

var sloID = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func (p *Planner) verify(app string, slos []string) *contract.VerifySpec {
	var ids []string
	for _, s := range slos {
		id := app + "-" + s
		if !sloID.MatchString(id) {
			return nil
		}
		ids = append(ids, regexp.QuoteMeta(id))
	}
	within, hold := p.Within, p.Hold
	if within == "" {
		within = "3d"
	}
	if hold == "" {
		hold = "1h"
	}
	return &contract.VerifySpec{Source: p.C.Source,
		Query:  fmt.Sprintf(`count(ALERTS{alertname=%q,alertstate="firing",slo=~"%s"}) or vector(0)`, AbsentAlert, strings.Join(ids, "|")),
		Expect: "== 0", Within: within, Hold: hold}
}

// Plan: the gap of a verdict.
func (p *Planner) Plan(ctx context.Context, v Verdict) (Gap, error) {
	g := Gap{Verdict: v}
	switch v.Kind {
	case KindIdleTarget:
		return p.idle(ctx, g)
	case KindLabelDrift:
		return p.drift(g), nil
	case KindPresent:
		g.Key = KindPresent + "/" + v.SLO
		g.ReportOnly = "SLI 现在有数据，不是缺口"
	default:
		g.Key = v.Kind + "/" + v.Namespace + "/" + v.Target
		if a := p.Defs.AppOfNamespace(v.Namespace); a != nil {
			g.App, g.File = a.Name, a.File
			g.Key = v.Kind + "/" + a.Name + "/" + v.Target // one gap for all environments of the app
		}
		switch v.Side {
		case SideApp:
			g.ReportOnly = "问题在应用 / 部署一侧（不是 SLO 定义）：只出报告，附修改建议"
		default:
			g.ReportOnly = "判断不了是哪一边的问题：只出报告"
		}
	}
	return g, nil
}

// idle: the SLOs of the app that watch the idle target, every environment checked.
func (p *Planner) idle(ctx context.Context, g Gap) (Gap, error) {
	v := g.Verdict
	g.Key = KindIdleTarget + "/" + v.Namespace + "/" + v.Target
	a := p.Defs.AppOfNamespace(v.Namespace)
	if a == nil {
		g.ReportOnly = "SLO 定义里找不到 namespace " + v.Namespace + " 属于哪个应用（obsgap.definitions）：只出报告"
		return g, nil
	}
	g.App, g.File = a.Name, a.File
	g.Key = KindIdleTarget + "/" + a.Name + "/" + v.Target
	tl := p.C.targetLabel()
	envSet := map[string]bool{}
	var slos []SLO
	for _, s := range a.SLOs {
		sel, err := a.Selector(s, v.Namespace)
		if err != nil {
			continue
		}
		if t, ok := sel.Eq(tl); ok && t == v.Target {
			slos = append(slos, s)
			g.SLOs = append(g.SLOs, s.Name)
			for _, e := range a.SLOEnvs(s) {
				envSet[e] = true
			}
		}
	}
	if len(slos) == 0 {
		g.Fixed = fmt.Sprintf("%s 里已经没有看 %s=%q 的 SLO（定义已经改过）", a.File, tl, v.Target)
		return g, nil
	}
	g.Envs = map[string]string{}
	var busy []string
	unknown := false
	envs := make([]string, 0, len(envSet))
	for e := range envSet {
		envs = append(envs, e)
	}
	sort.Strings(envs)
	for _, e := range envs {
		n, seen, ev, err := p.C.CallsTo(ctx, a.Namespace(e), v.Target, v.At)
		if err != nil {
			return g, err
		}
		g.Evidence = append(g.Evidence, ev...)
		switch {
		case n >= 1:
			g.Envs[e] = "busy"
			busy = append(busy, e)
		case seen:
			g.Envs[e] = "idle"
		default:
			g.Envs[e] = "unknown"
			unknown = true
		}
	}
	if unknown {
		g.ReportOnly = "有环境看不到调用方的出站指标，不能确定那里也没有流量：只出报告"
		return g, nil
	}
	if len(busy) == 0 {
		g.Fix = &contract.FixSpec{Plugin: Plugin, Op: OpRetireSLO, File: a.File,
			Fields: map[string]any{"slos": g.SLOs}}
	} else {
		g.Fix = &contract.FixSpec{Plugin: Plugin, Op: OpSetEnvironments, File: a.File,
			Fields: map[string]any{"slos": g.SLOs, "environments": busy}}
	}
	// capacity.slos naming a retired SLO: the plugin drops it from there too (it refuses when nothing would be left)
	g.Verify = p.verify(a.Name, g.SLOs)
	return g, nil
}

// drift: one SLO's matcher follows the label's new value.
func (p *Planner) drift(g Gap) Gap {
	v := g.Verdict
	g.Key = KindLabelDrift + "/" + v.SLO + "/" + v.Label + "/" + v.From
	a, s := p.Defs.Find(v.SLO)
	if s == nil {
		g.Fixed = "SLO " + v.SLO + " 已经不在定义里"
		return g
	}
	g.App, g.File, g.SLOs = a.Name, a.File, []string{s.Name}
	sel, err := a.Selector(*s, v.Namespace)
	if err != nil {
		g.ReportOnly = err.Error()
		return g
	}
	if cur, ok := sel.Eq(v.Label); !ok || cur != v.From {
		g.Fixed = fmt.Sprintf("SLO %s 的 %s 已经不是 %q", v.SLO, v.Label, v.From)
		return g
	}
	g.Fix = &contract.FixSpec{Plugin: Plugin, Op: OpSetMatcher, File: a.File,
		Fields: map[string]any{"slo": s.Name, "label": v.Label, "from": v.From, "to": v.To}}
	g.Verify = p.verify(a.Name, g.SLOs)
	return g
}
