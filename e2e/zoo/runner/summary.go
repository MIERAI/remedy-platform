package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

func mark(ok bool) string {
	if ok {
		return "✅"
	}
	return "❌"
}

func secs(v *float64) string {
	if v == nil {
		return "—"
	}
	d := time.Duration(*v) * time.Second
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

var outcomeText = map[string]string{
	"resolved": "已修好(PR 合并 + 确认)", "mitigated": "止血", "not-effective": "修法无效", "report-only": "只出报告",
	"no-fix": "不修(L0)", "rejected": "PR 被拒", "no-incident": "有告警但没开事件", "undetected": "没检测到", "closed": "诊断前已恢复",
	"quiet": "没有事件", "l0-only": "只有 L0 事件(不修)",
}

func outcomeName(o string) string {
	if t, ok := outcomeText[o]; ok {
		return t
	}
	if strings.HasPrefix(o, "false-positive:") {
		return "误报 " + strings.TrimPrefix(o, "false-positive:") + " 个事件"
	}
	if strings.HasPrefix(o, "no-fix:") {
		return "没给修法(" + strings.TrimPrefix(o, "no-fix:") + " 结论, 停在 no-fix)"
	}
	if strings.HasPrefix(o, "timeout:") {
		return "超时(停在 " + strings.TrimPrefix(o, "timeout:") + ")"
	}
	return o
}

func fixName(f string) string {
	switch f {
	case "":
		return "—"
	case "none":
		return "不修"
	case "rollback":
		return "回滚"
	case "manual":
		return "人工改(不在修法白名单)"
	}
	return strings.TrimPrefix(f, "gitops/")
}

// summary: summary.md (Chinese) — the score table, the coverage matrix and the gaps.
func summary(run Run, catalog []*Scenario) string {
	var b strings.Builder
	order := map[string]int{}
	for i, s := range catalog {
		order[s.ID] = i
	}
	var rs, controls []Result
	for _, r := range run.Results {
		if r.Control {
			controls = append(controls, r)
		} else {
			rs = append(rs, r)
		}
	}
	sort.SliceStable(rs, func(i, j int) bool { return order[rs[i].ID] < order[rs[j].ID] })
	sort.SliceStable(controls, func(i, j int) bool { return order[controls[i].ID] < order[controls[j].ID] })

	fmt.Fprintf(&b, "# 故障动物园（fault zoo）结果 %s\n\n", run.Started.Local().Format("2006-01-02"))
	fmt.Fprintf(&b, "- 模型: `%s`（Ollama）; remedy-platform `%s`; storefront `%s`\n", run.Model, run.Remedy, run.Tag)
	fmt.Fprintf(&b, "- 运行: %s → %s（本机 k3d 集群 remedy-zoo）\n", run.Started.Local().Format("15:04"), run.Finished.Local().Format("15:04"))
	fmt.Fprintf(&b, "- 标准答案 = 场景定义的类别；诊断结果已按标准答案自动标注进 **zoo 自己的经验库**（zoo/synthetic，与真实经验库分开）\n")
	fmt.Fprintf(&b, "- 准确率闸门: `gate.lab_bypass`（仅实验环境）放行 L0/L1/L2 的 AI 结论; L3/L4 照常只出报告\n\n")

	var n, det, diag, fix, out, rec int
	for _, r := range rs {
		if r.Invalid != "" {
			continue
		}
		n++
		det += b2i(r.Detected)
		diag += b2i(r.DiagnosisCorrect)
		fix += b2i(r.FixMatches)
		out += b2i(r.OutcomeMatches)
		rec += b2i(r.Recovered)
	}
	fmt.Fprintf(&b, "**得分**（有效场景 %d 个）: 检测 %d/%d · 诊断类别 %d/%d · 修法 %d/%d · 结果符合预期 %d/%d · 系统恢复 %d/%d\n\n", n, det, n, diag, n, fix, n, out, n, rec, n)

	b.WriteString("## 每个场景\n\n")
	b.WriteString("| 场景 | 期望类别 | 检测 | 诊断（谁） | 修法（期望） | PR | 结果（期望） | 恢复 | 用时 |\n|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range rs {
		if r.Invalid != "" {
			fmt.Fprintf(&b, "| %s | %s | 无效：%s | | | | | | |\n", r.ID, r.Category, mdCell(r.Invalid))
			continue
		}
		d := "—"
		if r.Diagnosed != "" {
			d = fmt.Sprintf("%s %s（%s）", mark(r.DiagnosisCorrect), r.Diagnosed, r.DiagnosedBy)
		}
		fmt.Fprintf(&b, "| %s | %s | %s %s | %s | %s %s（%s） | %s | %s %s（%s） | %s %s | %s |\n",
			r.ID, r.Category, mark(r.Detected), secs(r.DetectSec), d,
			mark(r.FixMatches), fixName(r.FixProposed), fixName(r.ExpectedFix),
			pr(r), mark(r.OutcomeMatches), outcomeName(r.Outcome), outcomeName(r.ExpectedOutcome),
			mark(r.Recovered), secs(r.RecoverSec), secs(&r.DurationSec))
	}

	b.WriteString("\n## 覆盖矩阵（类别 × 检测 / 诊断 / 修法 / 恢复）\n\n| 类别 | 场景 | 检测 | 诊断 | 修法 | 恢复 |\n|---|---|---|---|---|---|\n")
	cats := map[string][]Result{}
	var names []string
	for _, r := range rs {
		if _, ok := cats[r.Category]; !ok {
			names = append(names, r.Category)
		}
		cats[r.Category] = append(cats[r.Category], r)
	}
	for _, c := range names {
		var ids []string
		var d, g, f, v []bool
		for _, r := range cats[c] {
			if r.Invalid != "" {
				continue
			}
			ids = append(ids, r.ID)
			d, g, f, v = append(d, r.Detected), append(g, r.DiagnosisCorrect), append(f, r.FixMatches), append(v, r.Recovered)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", c, strings.Join(ids, ", "), marks(d), marks(g), marks(f), marks(v))
	}

	b.WriteString("\n## 缺口（结果和预期不符的场景）\n\n")
	gaps := 0
	for _, r := range rs {
		if r.Invalid != "" || (r.OutcomeMatches && r.DiagnosisCorrect && r.FixMatches) {
			continue
		}
		gaps++
		var why []string
		if !r.Detected {
			why = append(why, "没有告警")
		} else if !r.Incident {
			why = append(why, "告警响了但 remedy 没开事件")
		}
		if r.Incident && !r.DiagnosisCorrect {
			why = append(why, fmt.Sprintf("诊断成 %s（应为 %s）", orDash(r.Diagnosed), r.Category))
		}
		if !r.FixMatches {
			why = append(why, fmt.Sprintf("修法 %s（应为 %s）", fixName(r.FixProposed), fixName(r.ExpectedFix)))
		}
		if !r.OutcomeMatches {
			why = append(why, fmt.Sprintf("结果 %s（应为 %s）", outcomeName(r.Outcome), outcomeName(r.ExpectedOutcome)))
		}
		fmt.Fprintf(&b, "- **%s**: %s\n", r.ID, strings.Join(why, "；"))
		for _, ir := range r.Incidents {
			if ir.Reason != "" && ir.ID != "" {
				fmt.Fprintf(&b, "  - %s（%s, %s）: %s\n", ir.ID, ir.Kind, orDash(ir.Category), mdCell(tail(ir.Reason, 300)))
			}
		}
	}
	if gaps == 0 {
		b.WriteString("（没有）\n")
	}

	if len(controls) > 0 {
		b.WriteString("\n## 对照组（没有故障）: 误报\n\n只有「没有事件」或「事件以 L0 结束、不提修法、不开 PR」才算对。\n\n")
		b.WriteString("| 场景 | 告警 | 事件 | 误报事件 | 提出修法 | 开 PR | 结果 |\n|---|---|---|---|---|---|---|\n")
		for _, r := range controls {
			if r.Invalid != "" {
				fmt.Fprintf(&b, "| %s | 无效：%s | | | | | |\n", r.ID, mdCell(r.Invalid))
				continue
			}
			fmt.Fprintf(&b, "| %s | %s | %d | %d | %d | %d | %s %s |\n", r.ID, orDash(strings.Join(r.Alerts, ", ")),
				len(r.Incidents), r.FPIncidents, r.FPFixes, r.FPPRs, mark(r.OutcomeMatches), outcomeName(r.Outcome))
		}
	}

	b.WriteString("\n## 事件明细\n\n| 场景 | 事件 | 症状 | 目标 | 诊断 | 修法 | 止血 | 状态 | 标注 |\n|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range append(append([]Result(nil), rs...), controls...) {
		for _, ir := range r.Incidents {
			by := ir.By
			if ir.Rule != "" {
				by += "/" + ir.Rule
			}
			mit := orDash(ir.Mitigation)
			if ir.MitigationOutcome != "" {
				mit += " → " + ir.MitigationOutcome
			} else if ir.MitigationReason != "" {
				mit += "（只出报告）"
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s %s %s | %s | %s | %s | %s |\n", r.ID, ir.ID, ir.Kind, ir.Target,
				orDash(ir.Category), ir.Layer, by, orDash(ir.Fix), mit, ir.State, orDash(ir.Label))
		}
	}
	errs := false
	for _, r := range append(append([]Result(nil), rs...), controls...) {
		if len(r.Errors) > 0 {
			if !errs {
				b.WriteString("\n## remedy / runner 的错误\n\n")
				errs = true
			}
			fmt.Fprintf(&b, "- **%s**\n", r.ID)
			for _, e := range r.Errors {
				fmt.Fprintf(&b, "  - `%s`\n", strings.ReplaceAll(tail(e, 400), "`", "'"))
			}
		}
	}
	b.WriteString("\n证据: 每个场景一个目录（`incidents.json` 诊断全文 / `timeline.jsonl` 告警与每轮结果 / `prs/` PR 正文和 diff / `pods-*.txt` / `events.txt` / `remedy.log`）。\n")
	return b.String()
}

func pr(r Result) string {
	if !r.PROpened {
		return "—"
	}
	return "✅ " + secs(r.PRSec)
}

func marks(v []bool) string {
	if len(v) == 0 {
		return "—"
	}
	var s []string
	for _, x := range v {
		s = append(s, mark(x))
	}
	return strings.Join(s, "")
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func mdCell(s string) string {
	return strings.NewReplacer("|", "\\|", "\n", " ").Replace(s)
}
