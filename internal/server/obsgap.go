package server

// SLI gaps (design §6.11): an SLI-absent symptom (slo-platform's SLOMetricAbsent) gets a deterministic check of
// which side is wrong — the SLO / alert definition or the application's export (internal/obsgap) — next to the
// diagnosis, whatever the diagnoser concluded. The result is a section of its own next to the report. An
// alert-side gap with a mechanical change may (observability_gap.open_prs, mode pr) become an incident of its
// own — one per distinct gap, not per incident — diagnosed by the check (rule obsgap/<kind>) and sent through
// the normal propose path (L-level scope, verify, op precision, PR budget, rejection memory, the plugin's own
// refusals). App-side gaps are only reported, with a suggestion.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/alertrule"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/obsgap"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// SourceObsGap: the symptom source of the incidents a definition-side gap opens.
const SourceObsGap = "obsgap"

// CategoryObsGap: the category of those incidents (L2 in the vocabulary: the definition is the spec).
const CategoryObsGap = "observability_gap"

// ObsGap: the SLI-gap hook.
type ObsGap struct {
	Classifier *obsgap.Classifier
	// Defs: the SLO definitions (a fresh checkout of the definitions repo, or a local directory); done
	// releases it.
	Defs func(ctx context.Context) (defs *obsgap.Defs, done func(), err error)
	// Rules: optional; alerting rules, for the selector when the definitions do not have the SLO.
	Rules alertrule.Lister
	// Repo: the definitions repo (forge id) the change goes to.
	Repo    string
	Reports string // directory: <date>/<incident>.obsgap.md / .json
	OpenPRs bool
}

// IsSLIAbsent: the symptom is an absent SLI (slo-platform preset kind sli-absent, or the alert itself).
func IsSLIAbsent(s contract.Symptom) bool {
	return s.Kind == "sli-absent" || s.Labels["alertname"] == obsgap.AbsentAlert
}

// GapInput: the classifier input of a symptom — the selector from the definitions (the SLO the alert names),
// else from the alerting rule's absent() expression.
func GapInput(ctx context.Context, s contract.Symptom, defs *obsgap.Defs, rules alertrule.Lister) (obsgap.Input, error) {
	slo, ns := s.Labels["slo"], s.Labels["namespace"]
	if ns == "" {
		ns = s.Target.Namespace
	}
	in := obsgap.Input{SLO: slo, Namespace: ns, At: s.StartsAt}
	if a, o := defs.Find(slo); o != nil {
		sel, err := a.Selector(*o, ns)
		if err == nil {
			in.Selector = sel
			return in, nil
		}
	}
	if rules != nil {
		rs, err := rules.AlertRules(ctx)
		if err != nil {
			return in, err
		}
		if m, _ := alertrule.Match(rs, s.Labels["alertname"], s.Labels); len(m) > 0 {
			sel, err := obsgap.ParseAbsent(m[0].Query)
			if err == nil {
				in.Selector = sel
				return in, nil
			}
		}
	}
	return in, fmt.Errorf("obsgap: no selector for slo %q (not in the definitions, no absent() rule)", slo)
}

// Check: the gap of one SLI-absent symptom.
func (h *ObsGap) Check(ctx context.Context, s contract.Symptom) (obsgap.Gap, error) {
	defs, done, err := h.Defs(ctx)
	if err != nil {
		return obsgap.Gap{}, fmt.Errorf("obsgap definitions: %w", err)
	}
	defer done()
	in, err := GapInput(ctx, s, defs, h.Rules)
	if err != nil {
		if a, o := defs.Find(in.SLO); o == nil && a == nil && defs.AppOfNamespace(in.Namespace) != nil && in.SLO != "" {
			// the app is defined but the SLO is not: retired since the alert fired (dedupe: no change to propose)
			v := obsgap.Verdict{Kind: obsgap.KindSLOGone, Side: obsgap.SideNone, SLO: in.SLO, Namespace: in.Namespace, At: in.At.UTC(),
				Summary: "告警的 SLO 已经不在定义里（告警之后被退役或改名），不再检查。"}
			return obsgap.Gap{Key: obsgap.KindSLOGone + "/" + in.SLO, Verdict: v, Fixed: "SLO " + in.SLO + " 已经不在定义里"}, nil
		}
		return obsgap.Gap{}, err
	}
	v, err := h.Classifier.Classify(ctx, in)
	if err != nil {
		return obsgap.Gap{}, err
	}
	return (&obsgap.Planner{C: h.Classifier, Defs: defs}).Plan(ctx, v)
}

// obsGap: the hook after a diagnosis (both modes).
func (s *Server) obsGap(ctx context.Context, r *Report, inc port.Incident, now time.Time) {
	h := s.d.ObsGap
	if h == nil || inc.Symptom.Source == SourceObsGap || !IsSLIAbsent(inc.Symptom) {
		return
	}
	g, err := h.Check(ctx, inc.Symptom)
	if err != nil {
		r.fail(fmt.Errorf("obsgap %s: %w", inc.ID, err))
		return
	}
	md := "# SLI 缺失的检查 " + inc.ID + "\n\n"
	if d := inc.Diagnosis; d != nil && d.Conclusion != nil {
		md += fmt.Sprintf("诊断（%s）的结论是 `%s`；下面是平台自己的确定性检查，不依赖那个结论。\n\n", byText(d), d.Conclusion.Category)
	}
	md += g.Markdown()
	if h.OpenPRs {
		if id, why, err := s.openGap(ctx, inc, g, now); err != nil {
			r.fail(fmt.Errorf("obsgap %s: %w", inc.ID, err))
		} else if id != "" {
			md += "\n定义一侧的缺口开成了事件 " + id + "，走正常的提案路径（闸门照旧）。\n"
			r.Opened = append(r.Opened, id)
		} else if why != "" {
			md += "\n没有开事件：" + why + "\n"
		}
	}
	day := inc.CreatedAt
	if day.IsZero() {
		day = inc.Symptom.StartsAt
	}
	p := filepath.Join(h.Reports, day.UTC().Format("2006-01-02"), inc.ID+".obsgap.md")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err == nil {
		err = os.WriteFile(p, []byte(md), 0o644)
		if err == nil {
			if b, e := json.MarshalIndent(g, "", "  "); e == nil {
				_ = os.WriteFile(strings.TrimSuffix(p, ".md")+".json", append(b, '\n'), 0o644)
			}
		}
		if err != nil {
			r.fail(fmt.Errorf("obsgap report: %w", err))
			return
		}
	}
	r.Gaps = append(r.Gaps, p)
	s.d.Log.Info("sli gap", "incident", inc.ID, "kind", g.Verdict.Kind, "side", g.Verdict.Side, "key", g.Key, "fix", g.Fix != nil && g.ReportOnly == "" && g.Fixed == "", "report", p)
}

// openGap: an alert-side gap with a change → an incident in state diagnosed (one per gap key: an open incident
// with the same fingerprint is reused). "" + why = not opened.
func (s *Server) openGap(ctx context.Context, from port.Incident, g obsgap.Gap, now time.Time) (string, string, error) {
	h := s.d.ObsGap
	switch {
	case g.Verdict.Side != obsgap.SideAlert:
		return "", "问题不在告警 / SLO 定义一侧，只出报告", nil
	case g.Fixed != "":
		return "", g.Fixed, nil
	case g.Fix == nil || g.ReportOnly != "":
		return "", firstNonEmpty(g.ReportOnly, "没有机械的修改"), nil
	case h.Repo == "":
		return "", "没有配置定义仓库（observability_gap.definitions.repo）", nil
	}
	sy := contract.Symptom{Schema: contract.SchemaSymptom, ID: "gap-" + strings.NewReplacer("/", "-", " ", "_").Replace(g.Key),
		Fingerprint: SourceObsGap + "/" + g.Key, Kind: "custom", Source: SourceObsGap, StartsAt: now,
		Target:  contract.Target{Kind: "slo-definitions", Name: g.App, Repo: h.Repo},
		Summary: fmt.Sprintf("SLI 缺失（%s，%s 起）：%s", g.Verdict.SLO, from.ID, obsgap.KindText[g.Verdict.Kind]),
		Labels:  map[string]string{"remedy_gap_from": from.ID, "slo": g.Verdict.SLO, "namespace": g.Verdict.Namespace, "alertname": obsgap.AbsentAlert}}
	if ex, err := s.d.Store.FindOpenByFingerprint(ctx, sy.Fingerprint); err != nil {
		return "", "", err
	} else if ex != nil {
		return "", "同一个缺口已经有事件 " + ex.ID + " 在处理", nil
	}
	var claims []contract.Claim
	for _, e := range append(append([]contract.Evidence{}, g.Verdict.Evidence...), g.Evidence...) {
		claims = append(claims, contract.Claim{Evidence: e, Rechecked: true, Holds: true})
	}
	d := contract.Diagnosis{Schema: contract.SchemaDiagnosis, ID: "diag-" + sy.ID, Symptom: sy.ID, By: "rule", Rule: "obsgap/" + g.Verdict.Kind,
		Hypotheses: []contract.Hypothesis{{Statement: g.Verdict.Summary, Claims: claims, Accepted: true}},
		Conclusion: &contract.Conclusion{Category: CategoryObsGap, Layer: contract.L2Spec, Cause: g.Verdict.Summary},
		Excludes:   []string{"改应用的埋点：目标的抓取和导出都正常（见证据），缺的是流量 / 标签值，不是计数"},
		Fix:        g.Fix, Verify: g.Verify, At: now}
	if g.Verdict.Kind == obsgap.KindLabelDrift {
		d.Excludes = []string{"把应用的标签值改回去：新值是应用现在的样子，定义跟着改（如果新值是错的，拒绝这个 PR 并写理由）"}
	}
	inc := port.Incident{ID: incidentID(sy), Symptom: sy, State: StateDiagnosed, Diagnosis: &d, CreatedAt: now, UpdatedAt: now}
	if err := s.d.Store.PutIncident(ctx, inc); err != nil {
		return "", "", err
	}
	return inc.ID, "", nil
}

// ObsGapConfig: observability_gap in remedy.yaml.
type ObsGapConfig struct {
	Source      string `yaml:"source"` // a prometheus source (the checks and the verify query)
	Definitions struct {
		Repo string `yaml:"repo,omitempty"` // forge repo of the slo-platform instance (checkout per check)
		Dir  string `yaml:"dir,omitempty"`  // or a local checkout (read-only)
		Glob string `yaml:"glob,omitempty"` // default */app.yaml
	} `yaml:"definitions"`
	TargetLabel string `yaml:"target_label,omitempty"` // default app
	// Callers: the callers' outbound counter naming the target in a label (obsgap.Callers).
	Callers *struct {
		Metric string   `yaml:"metric"`
		Label  string   `yaml:"label"`
		Window Duration `yaml:"window,omitempty"`
	} `yaml:"callers,omitempty"`
	Lookback Duration `yaml:"lookback,omitempty"` // default 24h
	Reports  string   `yaml:"reports,omitempty"`  // default: reports (report-only) or <state>/obsgap
	OpenPRs  bool     `yaml:"open_prs,omitempty"` // mode pr only
}

func (c *Config) checkObsGap() error {
	g := c.ObsGap
	if g == nil {
		return nil
	}
	if _, ok := c.Sources[g.Source]; !ok {
		return fmt.Errorf("observability_gap.source %q is not a source", g.Source)
	}
	if (g.Definitions.Repo == "") == (g.Definitions.Dir == "") {
		return fmt.Errorf("observability_gap.definitions: exactly one of repo / dir")
	}
	if g.OpenPRs && (c.ReportOnly() || g.Definitions.Repo == "") {
		return fmt.Errorf("observability_gap.open_prs: needs mode pr and definitions.repo (the PR target)")
	}
	if r := g.Callers; r != nil && (r.Metric == "" || r.Label == "") {
		return fmt.Errorf("observability_gap.callers: metric and label are required")
	}
	if g.Reports == "" && c.Reports == "" && c.State == "" {
		return fmt.Errorf("observability_gap.reports (or reports / state) is required")
	}
	return nil
}

// BuildObsGap: the hook from the config (nil when not configured).
func (c *Config) BuildObsGap(proms map[string]*prometheus.Source, f port.Forge) (*ObsGap, error) {
	g := c.ObsGap
	if g == nil {
		return nil, nil
	}
	src := proms[g.Source]
	cl := &obsgap.Classifier{Q: src, Source: g.Source, TargetLabel: g.TargetLabel, Lookback: time.Duration(g.Lookback)}
	if r := g.Callers; r != nil {
		cl.Callers = &obsgap.Callers{Metric: r.Metric, Label: r.Label, Window: time.Duration(r.Window)}
	}
	h := &ObsGap{Classifier: cl, Rules: src, Repo: g.Definitions.Repo, OpenPRs: g.OpenPRs}
	h.Reports = c.Path(firstNonEmpty(g.Reports, c.Reports, filepath.Join(c.State, "obsgap")))
	glob := g.Definitions.Glob
	if dir := g.Definitions.Dir; dir != "" {
		dir = c.Path(dir)
		h.Defs = func(context.Context) (*obsgap.Defs, func(), error) {
			d, errs := obsgap.LoadDefs(dir, glob)
			if d == nil {
				return nil, nil, errs[0]
			}
			return d, func() {}, nil
		}
		return h, nil
	}
	if f == nil {
		return nil, fmt.Errorf("observability_gap.definitions.repo needs a forge (checkout)")
	}
	repo := g.Definitions.Repo
	h.Defs = func(ctx context.Context) (*obsgap.Defs, func(), error) {
		wd, err := f.Checkout(ctx, repo)
		if err != nil {
			return nil, nil, err
		}
		d, errs := obsgap.LoadDefs(wd, glob)
		if d == nil {
			os.RemoveAll(wd)
			return nil, nil, errs[0]
		}
		return d, func() { os.RemoveAll(wd) }, nil
	}
	return h, nil
}
