package obsgap

import (
	"fmt"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

var sideText = map[string]string{
	SideAlert:   "告警 / SLO 定义一侧",
	SideApp:     "应用 / 部署一侧",
	SideNone:    "没有缺口",
	SideUnknown: "判断不了",
}

// KindText: the verdict kinds in Chinese.
var KindText = map[string]string{
	KindPresent:      "SLI 有数据",
	KindNotScraped:   "没有被抓取",
	KindLabelDrift:   "标签值变了",
	KindIdleTarget:   "目标没有流量",
	KindExportBroken: "有流量但没导出",
	KindUndetermined: "分不开",
	KindSLOGone:      "SLO 已不在定义里",
}

// FixText: the change in one line.
func FixText(g Gap) string {
	f := g.Fix
	if f == nil {
		return ""
	}
	list := func(k string) string {
		switch x := f.Fields[k].(type) {
		case []string:
			return strings.Join(x, ", ")
		case []any:
			var s []string
			for _, e := range x {
				s = append(s, fmt.Sprint(e))
			}
			return strings.Join(s, ", ")
		}
		return fmt.Sprint(f.Fields[k])
	}
	switch f.Op {
	case OpRetireSLO:
		return fmt.Sprintf("在 `%s` 里退役 SLO：%s", f.File, list("slos"))
	case OpSetEnvironments:
		return fmt.Sprintf("在 `%s` 里把 SLO %s 限定在有流量的环境：%s", f.File, list("slos"), list("environments"))
	case OpSetMatcher:
		return fmt.Sprintf("在 `%s` 里把 SLO %v 的 `%v=%q` 改成 `%v=%q`", f.File, f.Fields["slo"], f.Fields["label"], f.Fields["from"], f.Fields["label"], f.Fields["to"])
	}
	return f.Plugin + "/" + f.Op
}

// Markdown: the gap as a report section (Chinese).
func (g Gap) Markdown() string {
	var b strings.Builder
	v := g.Verdict
	fmt.Fprintf(&b, "## SLI 缺失：是哪一边的问题（确定性检查，不问模型）\n\n")
	fmt.Fprintf(&b, "- SLO：`%s`，namespace `%s`，选择器 `%s`\n", v.SLO, v.Namespace, v.Selector)
	fmt.Fprintf(&b, "- 判断：**%s**（`%s`）→ %s\n", KindText[v.Kind], v.Kind, sideText[v.Side])
	fmt.Fprintf(&b, "- 说明：%s\n", v.Summary)
	if v.Suggestion != "" {
		fmt.Fprintf(&b, "- 建议（应用一侧，只出报告）：%s\n", v.Suggestion)
	}
	fmt.Fprintf(&b, "- 缺口：`%s`（同一个缺口的多个事件只提一个修改）\n", g.Key)
	if len(g.Envs) > 0 {
		var es []string
		for e, s := range g.Envs {
			es = append(es, e+"="+s)
		}
		sort.Strings(es)
		fmt.Fprintf(&b, "- 各环境的调用量：%s\n", strings.Join(es, ", "))
	}
	switch {
	case g.Fixed != "":
		fmt.Fprintf(&b, "- 定义：%s → 不再提修改\n", g.Fixed)
	case g.Fix != nil && g.ReportOnly == "":
		fmt.Fprintf(&b, "- 定义的修改：%s\n", FixText(g))
		if g.Verify != nil {
			fmt.Fprintf(&b, "- 确认：`%s` %s（%s 内持续 %s）\n", g.Verify.Query, g.Verify.Expect, g.Verify.Within, g.Verify.Hold)
		}
	case g.Fix != nil:
		fmt.Fprintf(&b, "- 会提的修改：%s；但 %s\n", FixText(g), g.ReportOnly)
	default:
		fmt.Fprintf(&b, "- %s\n", g.ReportOnly)
	}
	b.WriteString("\n| 检查 | 查询 | 结果 |\n|---|---|---|\n")
	for _, e := range append(append([]contract.Evidence{}, v.Evidence...), g.Evidence...) {
		fmt.Fprintf(&b, "| %s | `%s` | %s |\n", e.Name, strings.ReplaceAll(e.Query, "|", `\|`), strings.ReplaceAll(e.Text, "|", `\|`))
	}
	return b.String()
}
