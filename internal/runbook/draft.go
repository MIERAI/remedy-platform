package runbook

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/obsgap"
)

// DefaultMin: incidents of one signature before a runbook is drafted.
const DefaultMin = 2

// DefaultEnvSuffixes: namespace suffixes that name an environment (<app>-<env>), stripped for the signature.
var DefaultEnvSuffixes = []string{"dev", "staging", "stg", "prod", "production", "test", "qa", "lab", "zoo", "zoob"}

// Signature: what makes incidents "the same kind": the category plus the workload with its environment stripped.
type Signature struct {
	Category string
	App      string // namespace without the environment suffix
	Workload string
}

// Slug: the runbook's file name (without .md).
func (s Signature) Slug() string {
	clean := regexp.MustCompile(`[^a-z0-9]+`)
	part := func(x string) string { return strings.Trim(clean.ReplaceAllString(strings.ToLower(x), "-"), "-") }
	w := part(s.Workload)
	if s.App != "" && s.App != s.Workload {
		w = part(s.App) + "-" + w
	}
	return part(s.Category) + "--" + w
}

// Grouper: records → signatures.
type Grouper struct {
	EnvSuffixes []string // nil = DefaultEnvSuffixes
	Min         int      // 0 = DefaultMin
}

func (g Grouper) app(ns string) string {
	sfx := g.EnvSuffixes
	if sfx == nil {
		sfx = DefaultEnvSuffixes
	}
	for _, e := range sfx {
		if strings.HasSuffix(ns, "-"+e) {
			return strings.TrimSuffix(ns, "-"+e)
		}
	}
	return ns
}

// Category: the category a record counts under — a human's correction first, then the diagnosis.
func Category(r Record) string {
	inc := r.Incident
	if o := inc.Outcome; o != nil && o.Human == "incorrect" && o.Actual != "" {
		return o.Actual
	}
	if d := inc.Diagnosis; d != nil && d.Conclusion != nil {
		return d.Conclusion.Category
	}
	return ""
}

// Of: the signature of a record (ok false: no category or no workload).
func (g Grouper) Of(r Record) (Signature, bool) {
	cat := Category(r)
	t := r.Incident.Symptom.Target
	if cat == "" || cat == "unknown" || t.Name == "" || r.Incident.Symptom.Source == "obsgap" || r.Incident.Symptom.Source == "horizontal-scan" {
		return Signature{}, false
	}
	return Signature{Category: cat, App: g.app(t.Namespace), Workload: t.Name}, true
}

// Group: signatures with at least Min records (sorted by slug), each group sorted by start time.
func (g Grouper) Group(rs []Record) map[Signature][]Record {
	min := g.Min
	if min <= 0 {
		min = DefaultMin
	}
	all := map[Signature][]Record{}
	for _, r := range rs {
		if s, ok := g.Of(r); ok {
			all[s] = append(all[s], r)
		}
	}
	for s, xs := range all {
		if len(xs) < min {
			delete(all, s)
			continue
		}
		sort.Slice(xs, func(i, j int) bool {
			a, b := xs[i].Incident.Symptom.StartsAt, xs[j].Incident.Symptom.StartsAt
			if !a.Equal(b) {
				return a.Before(b)
			}
			return xs[i].Incident.ID < xs[j].Incident.ID
		})
	}
	return all
}

// Prose: an optional model-written summary (a few sentences) from the deterministic facts.
type Prose func(ctx context.Context, facts string) (text, model string, err error)

// Markers around the generated part; anything outside them is the humans' and is kept on update.
const (
	BeginMarker = "<!-- remedy:begin (generated from incidents; edits inside are replaced on the next update) -->"
	EndMarker   = "<!-- remedy:end -->"
)

// The model's paragraph is marked: a draft that differs only there is not a change (the model is not
// deterministic; the facts are).
const (
	proseBegin = "<!-- remedy:prose -->"
	proseEnd   = "<!-- remedy:prose-end -->"
)

// StripProse: the text without the model's paragraph.
func StripProse(s string) string {
	for {
		i := strings.Index(s, proseBegin)
		j := strings.Index(s, proseEnd)
		if i < 0 || j < i {
			return s
		}
		s = s[:i] + strings.TrimPrefix(s[j+len(proseEnd):], "\n")
	}
}

// Draft: one runbook.
type Draft struct {
	Signature Signature
	Slug      string
	Records   []Record
	Body      string // the generated block, markers included
}

type counter map[string]int

func (c counter) add(k string) {
	if k != "" {
		c[k]++
	}
}

func (c counter) list() []string {
	ks := make([]string, 0, len(c))
	for k := range c {
		ks = append(ks, k)
	}
	sort.Slice(ks, func(i, j int) bool {
		if c[ks[i]] != c[ks[j]] {
			return c[ks[i]] > c[ks[j]]
		}
		return ks[i] < ks[j]
	})
	return ks
}

// generalize: the group's namespaces → a placeholder, so queries read as steps.
func generalize(q string, nss ...string) string {
	for _, ns := range nss {
		if ns != "" {
			q = strings.ReplaceAll(q, `"`+ns+`"`, `"<namespace>"`)
		}
	}
	return q
}

func layerOf(r Record) string {
	if d := r.Incident.Diagnosis; d != nil && d.Conclusion != nil {
		return string(d.Conclusion.Layer)
	}
	return ""
}

func diagnoser(r Record) string {
	d := r.Incident.Diagnosis
	switch {
	case d == nil:
		return "—"
	case d.By == "ai" || d.Model != "":
		return "AI " + d.Model
	case d.By == "rule":
		return "规则 " + d.Rule
	case d.By != "":
		return d.By
	}
	return "—"
}

func outcomeOf(r Record) string {
	inc := r.Incident
	if o := inc.Outcome; o != nil {
		s := o.State
		if o.Human != "" {
			s += "，人工标注 " + o.Human
			if o.Actual != "" {
				s += "（实际 " + o.Actual + "）"
			}
		}
		return s
	}
	return inc.State
}

// Build drafts the runbook of one group. prose may be nil.
func Build(ctx context.Context, sig Signature, rs []Record, prose Prose) (Draft, error) {
	d := Draft{Signature: sig, Slug: sig.Slug(), Records: rs}
	alerts, kinds, envs := counter{}, counter{}, counter{}
	labelVals := map[string]map[string]bool{}
	queries := counter{}
	queryNote := map[string]string{}
	hyps := counter{}
	excl := counter{}
	cats := counter{}
	fixes, verifies := counter{}, counter{}
	gapKinds, gapFixes, gapFixed, suggestions := counter{}, counter{}, counter{}, counter{}
	var gapRows []Record
	var nss []string
	for _, r := range rs {
		nss = append(nss, r.Incident.Symptom.Target.Namespace)
		if r.Gap != nil {
			nss = append(nss, r.Gap.Verdict.Namespace)
		}
	}
	for _, r := range rs {
		s := r.Incident.Symptom
		alerts.add(s.Labels["alertname"])
		kinds.add(s.Kind)
		envs.add(s.Target.Namespace)
		for k, v := range s.Labels {
			if k == "alertname" || k == "namespace" {
				continue
			}
			if labelVals[k] == nil {
				labelVals[k] = map[string]bool{}
			}
			labelVals[k][v] = true
		}
		if dg := r.Incident.Diagnosis; dg != nil {
			if dg.Conclusion != nil {
				cats.add(dg.Conclusion.Category + "（" + diagnoser(r) + "）")
			}
			for _, h := range dg.Hypotheses {
				if !h.Accepted {
					continue
				}
				hyps.add(oneLine(h.Statement, 220))
				for _, c := range h.Claims {
					if c.Rechecked && c.Holds {
						q := generalize(c.Evidence.Query, nss...)
						queries.add(q)
						if c.Expect != "" {
							queryNote[q] = "期望 " + c.Expect
						}
					}
				}
			}
			for _, x := range dg.Excludes {
				excl.add(oneLine(x, 200))
			}
			if dg.Fix != nil {
				fixes.add(fixText(*dg.Fix))
			}
			if dg.Verify != nil {
				verifies.add(fmt.Sprintf("`%s` %s（%s 内持续 %s）", generalize(dg.Verify.Query, nss...), dg.Verify.Expect, dg.Verify.Within, orDefault(dg.Verify.Hold, "1h")))
			}
		}
		if p := r.Incident.Proposal; p != nil {
			fixes.add(fixText(p.Change) + "（提案 " + p.ID + "）")
		}
		if g := r.Gap; g != nil {
			gapRows = append(gapRows, r)
			gapKinds.add(obsgap.KindText[g.Verdict.Kind] + "（`" + g.Verdict.Kind + "`）")
			if g.Fixed != "" {
				gapFixed.add(g.Fixed)
			}
			if g.Fix != nil {
				gapFixes.add(obsgap.FixText(*g))
			}
			if g.Verify != nil {
				verifies.add(fmt.Sprintf("`%s` %s（%s 内持续 %s）", g.Verify.Query, g.Verify.Expect, g.Verify.Within, g.Verify.Hold))
			}
			suggestions.add(g.Verdict.Suggestion)
		}
	}

	first, last := rs[0].Incident.Symptom.StartsAt, rs[len(rs)-1].Incident.Symptom.StartsAt
	title := fmt.Sprintf("%s/%s：%s", orDefault(sig.App, "—"), sig.Workload, sig.Category)
	if a := alerts.list(); len(a) > 0 {
		title += "（" + strings.Join(a, "、") + "）"
	}
	var b strings.Builder
	b.WriteString(BeginMarker + "\n")
	fmt.Fprintf(&b, "# Runbook 草稿：%s\n\n", title)
	fmt.Fprintf(&b, "> 由 remedy-platform 从 %d 个同类事件（类别 `%s`，workload `%s/%s`）生成，事件期间 %s – %s。**草稿：人审之前不是操作手册。** 标记之间的内容下次更新时会被重新生成，人写的内容放在标记之外。\n\n",
		len(rs), sig.Category, orDefault(sig.App, "—"), sig.Workload, first.UTC().Format("2006-01-02"), last.UTC().Format("2006-01-02"))

	facts := factsText(sig, rs, alerts, envs, gapKinds, gapFixed, gapFixes)
	b.WriteString("## 概要\n\n")
	b.WriteString(facts + "\n")
	if prose != nil {
		if txt, model, err := prose(ctx, facts); err == nil && strings.TrimSpace(txt) != "" {
			fmt.Fprintf(&b, "%s\n\n%s\n\n（上面一段由模型 %s 根据本页的事实改写，事实以下面各节为准。）\n%s\n", proseBegin, strings.TrimSpace(txt), model, proseEnd)
		}
	}

	b.WriteString("\n## 症状\n\n")
	if a := alerts.list(); len(a) > 0 {
		fmt.Fprintf(&b, "- 告警：%s\n", withCounts(alerts))
	}
	fmt.Fprintf(&b, "- 症状类型：%s\n", withCounts(kinds))
	fmt.Fprintf(&b, "- 出现的 namespace：%s\n", withCounts(envs))
	var common, varying []string
	keys := make([]string, 0, len(labelVals))
	for k := range labelVals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		vs := sortedKeys(labelVals[k])
		if len(vs) == 1 {
			common = append(common, k+"="+vs[0])
		} else {
			varying = append(varying, k+"="+strings.Join(vs, " | "))
		}
	}
	if len(common) > 0 {
		fmt.Fprintf(&b, "- 共同的标签：`%s`\n", strings.Join(common, ", "))
	}
	if len(varying) > 0 {
		fmt.Fprintf(&b, "- 各次不同的标签：`%s`\n", strings.Join(varying, "`; `"))
	}

	b.WriteString("\n## 先查这些（证据查询）\n\n")
	if len(gapRows) > 0 {
		b.WriteString("平台对 SLI 缺失的确定性检查（`<namespace>` 换成告警的 namespace，按告警开始的时刻执行；顺序就是判断顺序）：\n\n")
		seen := map[string]bool{}
		n := 0
		for _, r := range gapRows {
			for _, e := range append(append([]contract.Evidence{}, r.Gap.Verdict.Evidence...), r.Gap.Evidence...) {
				q := generalize(e.Query, nss...)
				if seen[e.Name+q] {
					continue
				}
				seen[e.Name+q] = true
				n++
				fmt.Fprintf(&b, "%d. %s：`%s`\n", n, e.Name, q)
			}
		}
		b.WriteString("\n")
	}
	if qs := queries.list(); len(qs) > 0 {
		b.WriteString("诊断里复核成立的查询（出现次数）：\n\n")
		for i, q := range qs {
			if i == 12 {
				fmt.Fprintf(&b, "- …另外 %d 条\n", len(qs)-12)
				break
			}
			note := ""
			if queryNote[q] != "" {
				note = "，" + queryNote[q]
			}
			fmt.Fprintf(&b, "- `%s`（%d 次%s）\n", q, queries[q], note)
		}
	} else if len(gapRows) == 0 {
		b.WriteString("（这些事件没有复核成立的查询。）\n")
	}

	b.WriteString("\n## 诊断步骤\n\n")
	if len(gapRows) > 0 {
		b.WriteString(sliAbsentSteps)
		fmt.Fprintf(&b, "\n这些事件的检查结果：%s。\n", withCounts(gapKinds))
	}
	if hs := hyps.list(); len(hs) > 0 {
		if len(gapRows) > 0 {
			b.WriteString("\n诊断（AI）当时的说法，仅供对照——它们的证据复核成立，但不等于结论正确；和上面的确定性检查不一致时以检查为准：\n\n")
		} else {
			b.WriteString("\n诊断给出过的、证据复核成立的假设（不等于正确，见下面「这些事件」的标注）：\n\n")
		}
		for i, h := range hs {
			if i == 6 {
				break
			}
			fmt.Fprintf(&b, "- %s（%d 次）\n", h, hyps[h])
		}
	}
	if es := excl.list(); len(es) > 0 {
		if len(gapRows) > 0 {
			b.WriteString("\n诊断（AI）当时排除的方向（同样仅供对照）：\n\n")
		} else {
			b.WriteString("\n排除过的方向：\n\n")
		}
		for i, e := range es {
			if i == 6 {
				break
			}
			fmt.Fprintf(&b, "- %s\n", e)
		}
	}

	b.WriteString("\n## 修法\n\n")
	wrote := false
	for _, f := range gapFixes.list() {
		fmt.Fprintf(&b, "- 定义一侧（平台的确定性检查给出的修改）：%s\n", f)
		wrote = true
	}
	for _, f := range gapFixed.list() {
		fmt.Fprintf(&b, "- 现状：%s\n", f)
		wrote = true
	}
	for _, s := range suggestions.list() {
		fmt.Fprintf(&b, "- 应用一侧（只出报告）：%s\n", s)
		wrote = true
	}
	for _, f := range fixes.list() {
		fmt.Fprintf(&b, "- 诊断提出的修法：%s（%d 次）\n", f, fixes[f])
		wrote = true
	}
	if !wrote {
		fmt.Fprintf(&b, "- 这些事件都没有平台能落地的修法（类别 `%s`，修复层 %s），由人处理。\n", sig.Category, layerOf(rs[0]))
	}

	b.WriteString("\n## 确认修好\n\n")
	if vs := verifies.list(); len(vs) > 0 {
		for _, v := range vs {
			fmt.Fprintf(&b, "- %s\n", v)
		}
	} else {
		b.WriteString("- 触发的告警不再响，且同一 namespace 里同一类告警一周内没有再出现。\n")
	}

	b.WriteString("\n## 这些事件\n\n| 事件 | 开始（UTC） | namespace | 诊断 | 类别 | 结果 |\n|---|---|---|---|---|---|\n")
	for _, r := range rs {
		inc := r.Incident
		cat := ""
		if dg := inc.Diagnosis; dg != nil && dg.Conclusion != nil {
			cat = dg.Conclusion.Category
			if dg.Conclusion.Confidence > 0 {
				cat += fmt.Sprintf("（%.2f）", dg.Conclusion.Confidence)
			}
		}
		if r.Gap != nil {
			cat += "；检查：" + r.Gap.Verdict.Kind
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", inc.ID, inc.Symptom.StartsAt.UTC().Format("2006-01-02 15:04"),
			orDefault(inc.Symptom.Target.Namespace, "—"), diagnoser(r), cat, outcomeOf(r))
	}
	b.WriteString("\n每个事件的报告（`<事件>.md`）和完整记录（`.incident.json` / `.ai.json` / `.obsgap.json`）在使用方的报告目录 / 数据仓库里，按事件 id 查找；这里不放链接（可能不公开）。\n")
	b.WriteString(EndMarker + "\n")
	d.Body = b.String()
	return d, nil
}

const sliAbsentSteps = `SLI 缺失（absent）先分清是哪一边的问题——告警 / SLO 的定义，还是应用的导出：

1. SLI 的选择器现在有没有序列：有 → 告警已经恢复，没有缺口。
2. 目标有没有被抓取（` + "`up`" + `）：没有 up 序列或全是 0 → ServiceMonitor / 端口 / pod 的问题（应用 / 部署一侧）。
3. 目标导出这个指标但标签值对不上：选择器里的某个标签在回看窗口之前有这个值、现在没有，且正好出现了一个新值 → 标签改名（例：路由改了），改 SLO 的 matchers（定义一侧）；新值不止一个或没有新值 → 人看。
4. 目标完全没有这个指标：看**调用方的出站指标**（例：` + "`upstream_requests_total{upstream=\"<目标>\"}`" + `）。
   - 调用方在、调用目标的次数为 0 → 没有流量：SLO 看的是没人走的路径（例如服务已经从请求路径上退出），退役 SLO 或只保留在有流量的环境（定义一侧）。按请求计数的指标在第一次请求之后才出现，重启之后到下一次请求之前又会消失。
   - 调用次数 > 0 → 请求到了、计数没出来：埋点 / registry 的问题（应用一侧）。
   - 看不到调用方的指标 → 分不开，人看。

注意：不要把**调用方自己的**序列（例如 web 的 ` + "`route=\"GET /{$}\"`" + `、` + "`app=\"web\"`" + `）当成目标的标签改了——去掉 ` + "`app`" + ` 之后查到的是别的服务。
`

func factsText(sig Signature, rs []Record, alerts, envs, gapKinds, gapFixed, gapFixes counter) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("%d 个事件，workload `%s/%s`，namespace：%s。", len(rs), orDefault(sig.App, "—"), sig.Workload, strings.Join(envs.list(), ", ")))
	if a := alerts.list(); len(a) > 0 {
		parts = append(parts, "告警："+strings.Join(a, ", ")+"。")
	}
	parts = append(parts, fmt.Sprintf("诊断的类别是 `%s`。", sig.Category))
	if len(gapKinds) > 0 {
		parts = append(parts, "平台的确定性检查："+withCounts(gapKinds)+"。")
	}
	for _, f := range gapFixed.list() {
		parts = append(parts, "定义的现状："+f+"。")
	}
	for _, f := range gapFixes.list() {
		parts = append(parts, "定义一侧应做的修改（平台的提案，本页不说明是否已经做了）："+f+"。")
	}
	return strings.Join(parts, "")
}

func withCounts(c counter) string {
	var out []string
	for _, k := range c.list() {
		out = append(out, fmt.Sprintf("%s ×%d", k, c[k]))
	}
	return strings.Join(out, "，")
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func fixText(f contract.FixSpec) string {
	s := f.Plugin + "/" + f.Op
	if f.File != "" {
		s += " " + f.File
	}
	if f.Path != "" {
		s += " " + f.Path
	}
	if f.Value != nil {
		s += fmt.Sprintf(" = %v", f.Value)
	}
	var ks []string
	for k := range f.Fields {
		if k == "remedy_proposal" || k == "remedy_track" {
			continue
		}
		ks = append(ks, k)
	}
	sort.Strings(ks)
	for _, k := range ks {
		s += fmt.Sprintf(" %s=%v", k, f.Fields[k])
	}
	return s
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// Merge: the file with its generated block replaced by body (anything outside the markers is kept). A file
// without markers gets the block appended after its content; an empty file is just the block.
func Merge(existing, body string) string {
	if strings.TrimSpace(existing) == "" {
		return body
	}
	i := strings.Index(existing, BeginMarker)
	j := strings.Index(existing, EndMarker)
	if i < 0 || j < i {
		return strings.TrimRight(existing, "\n") + "\n\n" + body
	}
	end := j + len(EndMarker)
	if end < len(existing) && existing[end] == '\n' {
		end++
	}
	return existing[:i] + body + existing[end:]
}
