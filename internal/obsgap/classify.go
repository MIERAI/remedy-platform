// Package obsgap: when an SLI's metric is absent (slo-platform's SLOMetricAbsent), decide with fixed,
// read-only queries WHICH SIDE is wrong — the alert / SLO definition or the application's export — and,
// for the definition side, the structured change to the definition (design §6.11).
//
// The AI diagnoser names such incidents observability_gap or no_traffic, but on the first real
// ones (2026-11-25, 6 SLOMetricAbsent of storefront api) its reasons were mostly wrong ("the app label
// changed to web", "the route changed to GET /{$}": those were the caller's own series). The checks here
// do not ask a model:
//
//	present        the selector matches now                       → nothing to do
//	not_scraped    no `up` series for the target, or all 0       → app / deploy side (ServiceMonitor, port)
//	label_drift    the target exports the metric, one label of the SLI's selector has new values and the
//	               expected one is gone                           → alert side when exactly one value is new
//	idle_target    the target exports nothing of the metric and its callers send it nothing
//	               (their outbound metric exists, calls to it = 0) → alert side: the SLO watches a path
//	               nobody uses (retire it, or keep it only in the environments that have traffic)
//	export_broken  callers do send requests, the target's metric is still absent → app side
//	               (instrumentation / exporter): report only, with a suggestion
//	undetermined   none of the above can be told apart (e.g. no caller metric)  → report only
package obsgap

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// Kinds.
const (
	KindPresent      = "present"
	KindNotScraped   = "not_scraped"
	KindLabelDrift   = "label_drift"
	KindIdleTarget   = "idle_target"
	KindExportBroken = "export_broken"
	KindUndetermined = "undetermined"
	// KindSLOGone: the alert's SLO is no longer in the definitions (already retired): nothing to check.
	KindSLOGone = "slo_gone"
)

// Sides: which side has to change.
const (
	SideNone    = "none"
	SideAlert   = "alert" // the SLO / alert definition (a PR may follow)
	SideApp     = "app"   // the application or its deployment (report only)
	SideUnknown = "unknown"
)

// Querier: instant vector queries with labels (prometheus.Source).
type Querier interface {
	Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error)
}

// Callers: how to see the requests other services send to the target — their outbound counter, with the
// target in one label (storefront: upstream_requests_total{upstream="api"}). Without it idle_target and
// export_broken cannot be told apart from the target alone (both: up == 1, the metric absent).
type Callers struct {
	Metric string        `yaml:"metric"`
	Label  string        `yaml:"label"`            // the label naming the called service
	Window time.Duration `yaml:"window,omitempty"` // calls counted over this window (default 30m)
}

// Classifier runs the checks.
type Classifier struct {
	Q      Querier
	Source string // source name recorded in the evidence
	// TargetLabel: the selector label that names the workload (default app).
	TargetLabel string
	Callers     *Callers
	// Lookback: label values that appeared since now-Lookback count as "new" (default 24h).
	Lookback time.Duration
}

// Input: one absent SLI.
type Input struct {
	SLO       string // the alert label slo (<app>-<slo name>)
	Namespace string
	At        time.Time // the symptom start: every query is evaluated there
	Selector  Selector
}

// Verdict: the result for one absent SLI in one namespace.
type Verdict struct {
	Kind       string              `json:"kind"`
	Side       string              `json:"side"`
	SLO        string              `json:"slo"`
	Namespace  string              `json:"namespace"`
	Target     string              `json:"target,omitempty"`
	Selector   string              `json:"selector"`
	Summary    string              `json:"summary"`              // Chinese, one or two sentences
	Suggestion string              `json:"suggestion,omitempty"` // app side: what to change there
	Label      string              `json:"label,omitempty"`      // label_drift
	From       string              `json:"from,omitempty"`       // label_drift: the expected value
	To         string              `json:"to,omitempty"`         // label_drift: the one new value
	Candidates []string            `json:"candidates,omitempty"` // label_drift: values seen now
	Calls      *float64            `json:"calls,omitempty"`      // callers → target over the window
	Evidence   []contract.Evidence `json:"evidence"`
	At         time.Time           `json:"at"`
}

func (c *Classifier) targetLabel() string {
	if c.TargetLabel != "" {
		return c.TargetLabel
	}
	return "app"
}

func (c *Classifier) lookback() time.Duration {
	if c.Lookback > 0 {
		return c.Lookback
	}
	return 24 * time.Hour
}

func (c *Classifier) window() time.Duration {
	if c.Callers != nil && c.Callers.Window > 0 {
		return c.Callers.Window
	}
	return 30 * time.Minute
}

// promDur: a Go duration as a PromQL range (whole minutes or seconds).
func promDur(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return fmt.Sprintf("%ds", d/time.Second)
}

// run: one query, recorded as evidence (the sum of the series as Value, the series as short Text).
func (c *Classifier) run(ctx context.Context, v *Verdict, name, expr string, at time.Time) ([]prometheus.Sample, error) {
	ss, err := c.Q.Vector(ctx, expr, at)
	if err != nil {
		return nil, fmt.Errorf("obsgap %s: %w", name, err)
	}
	e := contract.Evidence{Name: name, Source: c.Source, Query: expr, At: at.UTC()}
	if len(ss) > 0 {
		sum := 0.0
		for _, s := range ss {
			if !math.IsNaN(s.Value) {
				sum += s.Value
			}
		}
		e.Value = &sum
		e.Text = samplesText(ss, 5)
	} else {
		e.Text = "（空）"
	}
	v.Evidence = append(v.Evidence, e)
	return ss, nil
}

func samplesText(ss []prometheus.Sample, n int) string {
	var parts []string
	for i, s := range ss {
		if i == n {
			parts = append(parts, fmt.Sprintf("…共 %d 条", len(ss)))
			break
		}
		var ls []string
		for k, val := range s.Labels {
			if k != "__name__" {
				ls = append(ls, k+"="+val)
			}
		}
		sort.Strings(ls)
		parts = append(parts, fmt.Sprintf("{%s} %g", strings.Join(ls, ","), s.Value))
	}
	return strings.Join(parts, "; ")
}

func sum(ss []prometheus.Sample) float64 {
	t := 0.0
	for _, s := range ss {
		if !math.IsNaN(s.Value) {
			t += s.Value
		}
	}
	return t
}

func values(ss []prometheus.Sample, label string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range ss {
		if v, ok := s.Labels[label]; ok && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// Classify runs the checks for one absent SLI.
func (c *Classifier) Classify(ctx context.Context, in Input) (Verdict, error) {
	sel := in.Selector
	v := Verdict{SLO: in.SLO, Namespace: in.Namespace, Selector: sel.String(), At: in.At.UTC()}
	at := in.At
	tl := c.targetLabel()
	target, hasTarget := sel.Eq(tl)
	v.Target = target

	now, err := c.run(ctx, &v, "sli_series", "count("+sel.String()+")", at)
	if err != nil {
		return v, err
	}
	if len(now) > 0 && sum(now) > 0 {
		v.Kind, v.Side = KindPresent, SideNone
		v.Summary = "SLI 的序列现在存在，没有缺口（告警可能已经恢复）。"
		return v, nil
	}
	if !hasTarget {
		v.Kind, v.Side = KindUndetermined, SideUnknown
		v.Summary = fmt.Sprintf("SLI 的选择器里没有 %s=\"…\"，平台不知道是哪个 workload 应该导出它，判断不了是哪一边的问题。", tl)
		return v, nil
	}
	ns, _ := sel.Eq("namespace")
	tsel := fmt.Sprintf(`{namespace=%q,%s=%q}`, ns, tl, target)

	// 1. is the target scraped at all?
	up, err := c.run(ctx, &v, "target_up", "up"+tsel, at)
	if err != nil {
		return v, err
	}
	if len(up) == 0 || sum(up) == 0 {
		v.Kind, v.Side = KindNotScraped, SideApp
		if len(up) == 0 {
			v.Summary = fmt.Sprintf("Prometheus 没有抓取 %s（没有 up 序列）：SLI 缺失是因为没人抓它，不是 SLO 定义的问题。", target)
		} else {
			v.Summary = fmt.Sprintf("%s 的抓取全部失败（up == 0）：目标没在跑或指标端口不通。", target)
		}
		v.Suggestion = "检查目标的 ServiceMonitor / PodMonitor（选择的标签、端口名）和 pod 是否在跑；这是应用 / 部署一侧的修改，平台只出报告。"
		return v, nil
	}
	if _, err := c.run(ctx, &v, "target_samples", "sum(scrape_samples_scraped"+tsel+")", at); err != nil {
		return v, err
	}

	// 2. does the target export the metric under other label values?
	whole := sel.Only("namespace", tl)
	have, err := c.run(ctx, &v, "metric_of_target", "count("+whole.String()+")", at)
	if err != nil {
		return v, err
	}
	if len(have) > 0 && sum(have) > 0 {
		return c.drift(ctx, v, sel, tl, at)
	}

	// 3. the target exports nothing of this metric: do its callers send it requests?
	if c.Callers == nil || c.Callers.Metric == "" || c.Callers.Label == "" {
		v.Kind, v.Side = KindUndetermined, SideUnknown
		v.Summary = fmt.Sprintf("%s 被抓取但完全没有 %s：可能是没有请求（计数器在第一次请求后才出现），也可能是埋点坏了。没有配置调用方的出站指标（obsgap.callers），分不开。", target, sel.Metric)
		return v, nil
	}
	w := promDur(c.window())
	calls, err := c.run(ctx, &v, "callers_to_target",
		fmt.Sprintf(`sum(increase(%s{namespace=%q,%s=%q}[%s]))`, c.Callers.Metric, ns, c.Callers.Label, target, w), at)
	if err != nil {
		return v, err
	}
	n := sum(calls)
	v.Calls = &n
	if n >= 1 {
		v.Kind, v.Side = KindExportBroken, SideApp
		v.Summary = fmt.Sprintf("调用方在 %s 内向 %s 发了约 %.0f 次请求，%s 却完全没有 %s：请求到了，计数没出来。", w, target, n, target, sel.Metric)
		v.Suggestion = fmt.Sprintf("应用一侧：确认 %s 的请求处理都经过埋点（中间件、路由表），/metrics 用的是同一个 registry；修改在应用代码，平台只出报告。", target)
		return v, nil
	}
	seen, err := c.run(ctx, &v, "caller_metric_exists",
		fmt.Sprintf(`count by (%s) (%s{namespace=%q})`, c.Callers.Label, c.Callers.Metric, ns), at)
	if err != nil {
		return v, err
	}
	if len(seen) == 0 {
		v.Kind, v.Side = KindUndetermined, SideUnknown
		v.Summary = fmt.Sprintf("%s 被抓取但没有 %s；这个 namespace 里也没有调用方的出站指标 %s，分不开「没流量」和「埋点坏了」。", target, sel.Metric, c.Callers.Metric)
		return v, nil
	}
	v.Kind, v.Side = KindIdleTarget, SideAlert
	v.Summary = fmt.Sprintf("%s 被抓取（up == 1）但没有 %s；调用方的出站指标在（调用对象：%s），%s 内调用 %s 的次数为 0：没有流量，SLO 看的是一条没人走的路径。",
		target, sel.Metric, strings.Join(values(seen, c.Callers.Label), ", "), w, target)
	return v, nil
}

// drift: the target exports the metric, but not with the selector's label values.
func (c *Classifier) drift(ctx context.Context, v Verdict, sel Selector, tl string, at time.Time) (Verdict, error) {
	lb := promDur(c.lookback())
	var cands []string
	for _, l := range sel.EqNames() {
		if l == "namespace" || l == tl {
			continue
		}
		want, _ := sel.Eq(l)
		rest := sel.Without(l)
		cur, err := c.run(ctx, &v, "values_now_"+l, fmt.Sprintf("count by (%s) (%s)", l, rest.String()), at)
		if err != nil {
			return v, err
		}
		if len(cur) == 0 {
			continue // another label is the one that does not match
		}
		old, err := c.run(ctx, &v, "values_before_"+l, fmt.Sprintf("count by (%s) (%s offset %s)", l, rest.String(), lb), at)
		if err != nil {
			return v, err
		}
		was := map[string]bool{}
		for _, x := range values(old, l) {
			was[x] = true
		}
		var fresh []string
		for _, x := range values(cur, l) {
			if !was[x] {
				fresh = append(fresh, x)
			}
		}
		v.Label, v.From, v.Candidates = l, want, values(cur, l)
		cands = fresh
		if was[want] && len(fresh) == 1 {
			v.Kind, v.Side, v.To = KindLabelDrift, SideAlert, fresh[0]
			v.Summary = fmt.Sprintf("%s 仍在导出 %s，但 %s=%q 在 %s 前还有、现在没有；同时出现了一个新值 %q：标签值改了（例如路由改名），SLO 的选择器没跟上。",
				v.Target, sel.Metric, l, want, lb, fresh[0])
			return v, nil
		}
		break
	}
	v.Kind, v.Side = KindUndetermined, SideUnknown
	switch {
	case v.Label == "":
		v.Summary = fmt.Sprintf("%s 导出 %s，但去掉任何一个标签都对不上（多个标签同时变了？）。", v.Target, sel.Metric)
	case len(cands) == 0:
		v.Summary = fmt.Sprintf("%s 导出 %s（%s 现在有：%s），没有新出现的值：%s=%q 可能只是最近没有请求，或者被删掉了；需要人看调用方。",
			v.Target, sel.Metric, v.Label, strings.Join(v.Candidates, ", "), v.Label, v.From)
	default:
		v.Summary = fmt.Sprintf("%s 导出 %s，%s 新出现了 %d 个值（%s），不能机械地决定换成哪个。",
			v.Target, sel.Metric, v.Label, len(cands), strings.Join(cands, ", "))
	}
	return v, nil
}

// CallsTo: calls the callers sent to target in a namespace over the window, and whether the callers'
// metric exists there at all (false = cannot tell). Used to check every environment of an idle target.
func (c *Classifier) CallsTo(ctx context.Context, namespace, target string, at time.Time) (float64, bool, []contract.Evidence, error) {
	if c.Callers == nil {
		return 0, false, nil, nil
	}
	var v Verdict
	w := promDur(c.window())
	calls, err := c.run(ctx, &v, "callers_to_target",
		fmt.Sprintf(`sum(increase(%s{namespace=%q,%s=%q}[%s]))`, c.Callers.Metric, namespace, c.Callers.Label, target, w), at)
	if err != nil {
		return 0, false, nil, err
	}
	if n := sum(calls); n >= 1 {
		return n, true, v.Evidence, nil
	}
	seen, err := c.run(ctx, &v, "caller_metric_exists", fmt.Sprintf(`count(%s{namespace=%q})`, c.Callers.Metric, namespace), at)
	if err != nil {
		return 0, false, nil, err
	}
	return 0, len(seen) > 0 && sum(seen) > 0, v.Evidence, nil
}
