package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// RunSource: where the reporter finds the AI run of a symptom (AIFallback).
type RunSource interface {
	Take(symptomID string) *ai.Run
}

// MarkdownReporter writes one Chinese Markdown report per incident to Dir/<date>/<incident>.md, plus
// the AI run (queries, results, replies) as <incident>.ai.json when the AI diagnosed it.
type MarkdownReporter struct {
	Dir  string
	Runs RunSource // optional
}

var _ Reporter = (*MarkdownReporter)(nil)

func (m *MarkdownReporter) path(inc port.Incident) string {
	day := inc.CreatedAt
	if day.IsZero() {
		day = inc.Symptom.StartsAt
	}
	return filepath.Join(m.Dir, day.UTC().Format("2006-01-02"), inc.ID+".md")
}

func (m *MarkdownReporter) Report(_ context.Context, inc port.Incident) (string, error) {
	p := m.path(inc)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	var run *ai.Run
	if m.Runs != nil {
		run = m.Runs.Take(inc.Symptom.ID)
	}
	if run != nil {
		js, err := json.MarshalIndent(run, "", "  ")
		if err == nil {
			err = os.WriteFile(strings.TrimSuffix(p, ".md")+".ai.json", append(js, '\n'), 0o644)
		}
		if err != nil {
			return "", err
		}
	}
	// the incident itself (symptom, diagnosis, outcome) for tools that read reports later (remedy runbook)
	if js, err := json.MarshalIndent(inc, "", "  "); err == nil {
		if err := os.WriteFile(strings.TrimSuffix(p, ".md")+".incident.json", append(js, '\n'), 0o644); err != nil {
			return "", err
		}
	}
	return p, os.WriteFile(p, []byte(RenderReport(inc, run)), 0o644)
}

func (m *MarkdownReporter) Closed(_ context.Context, inc port.Incident, at time.Time, note string) error {
	f, err := os.OpenFile(m.path(inc), os.O_APPEND|os.O_WRONLY, 0o644)
	if os.IsNotExist(err) {
		return nil // the report was never written (e.g. reports directory changed)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "\n## 后续\n\n- %s：%s，事件关闭。\n", at.UTC().Format(time.RFC3339), note)
	return err
}

// RenderReport: the report of one incident in report-only mode.
func RenderReport(inc port.Incident, run *ai.Run) string {
	var b strings.Builder
	s := inc.Symptom
	d := inc.Diagnosis
	fmt.Fprintf(&b, "# 诊断报告 %s（只出报告）\n\n", inc.ID)

	b.WriteString("## 症状\n\n")
	fmt.Fprintf(&b, "- 类型：`%s`\n", s.Kind)
	fmt.Fprintf(&b, "- 对象：%s\n", targetText(s.Target))
	if s.Summary != "" {
		fmt.Fprintf(&b, "- 概要：%s\n", s.Summary)
	}
	fmt.Fprintf(&b, "- 开始：%s（查询都按这个时刻执行）\n", s.StartsAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- 来源：%s；症状 %s，指纹 `%s`\n", orDash(s.Source), s.ID, s.Fingerprint)
	if len(s.Labels) > 0 {
		keys := make([]string, 0, len(s.Labels))
		for k := range s.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, k+"="+s.Labels[k])
		}
		fmt.Fprintf(&b, "- 告警标签：`%s`\n", strings.Join(parts, ", "))
	}

	b.WriteString("\n## 结论\n\n")
	switch {
	case d == nil:
		b.WriteString("没有诊断。\n")
	case d.Conclusion == nil:
		fmt.Fprintf(&b, "**没有结论**（诊断方式：%s）。\n\n原因：%s\n", byText(d), orDash(d.Reason))
	default:
		c := d.Conclusion
		fmt.Fprintf(&b, "- 诊断方式：%s\n", byText(d))
		fmt.Fprintf(&b, "- 原因：%s\n", c.Cause)
		fmt.Fprintf(&b, "- 类别：`%s`，修复层：%s\n", c.Category, layerText(c.Layer))
		if d.By == "ai" {
			fmt.Fprintf(&b, "- 模型自报置信度：%.2f（仅供参考；是否可信看下面的复核和准确率闸门）\n", c.Confidence)
		}
	}

	if x := escalationOf(run); x != nil {
		if x.Skipped == "" {
			fmt.Fprintf(&b, "\n主模型 %s 的结果触发了升级（`%s`），上面是升级模型 %s 的诊断；两次的对比见「AI 调查过程」。\n", orDash(x.From), x.Trigger, orDash(x.To))
		} else {
			fmt.Fprintf(&b, "\n主模型的结果触发了升级（`%s`），但升级模型 %s 没有用上：%s\n", x.Trigger, orDash(x.To), x.Skipped)
		}
	}

	if d != nil && len(d.Hypotheses) > 0 {
		b.WriteString("\n## 证据（平台重新执行查询复核，不采信模型自己报的值）\n")
		for i, h := range d.Hypotheses {
			mark := "未通过"
			if h.Accepted {
				mark = "通过"
			}
			fmt.Fprintf(&b, "\n### 假设 %d：%s — %s\n\n", i, h.Statement, mark)
			if len(h.Claims) == 0 {
				b.WriteString("（没有可复核的证据）\n")
				continue
			}
			b.WriteString("| 查询 | 期望 | 复核结果 | 成立 |\n|---|---|---|---|\n")
			for _, cl := range h.Claims {
				ok := "✗"
				if cl.Holds {
					ok = "✓"
				}
				got := valueText(cl.Evidence)
				if cl.Note != "" && !cl.Holds {
					got += "（" + cl.Note + "）"
				}
				fmt.Fprintf(&b, "| `%s` | `%s` | %s | %s |\n", cell(cl.Evidence.Query, 300), cell(cl.Expect, 80), cell(got, 300), ok)
			}
		}
	}

	b.WriteString("\n## 如果不是只出报告模式，平台会怎么做\n\n")
	if d != nil && d.Mitigation != nil {
		writeMitigation(&b, d)
	}
	if rc := s.Annotations[contract.AnnotationRecentChange]; rc != "" {
		fmt.Fprintf(&b, "最近变更（平台从 kube-state-metrics 查到的上线记录）：\n\n```\n%s\n```\n\n", strings.TrimSpace(rc))
	}
	if d != nil && d.Mitigation != nil {
		b.WriteString("**第二步：根因修法**\n\n")
	}
	switch {
	case d == nil || d.Conclusion == nil:
		b.WriteString("没有通过复核的结论 → 不会提修法，同样只出报告。\n")
	case d.Conclusion.Layer == contract.L0NoFix:
		b.WriteString("修复层 L0（不修 / 外部原因）→ 不开 PR；记录，症状消失后关闭。\n")
	case d.Fix == nil:
		b.WriteString("有结论但没有可落地的结构化修法（规则没有 fix，或模型提出的修法不在白名单内）→ 不会开 PR，只出报告。\n")
	case d.Conclusion.Layer == contract.L3Code || d.Conclusion.Layer == contract.L4Factory || d.Fix.Plugin == "issue":
		fmt.Fprintf(&b, "修复层 %s（代码 / 工厂）→ 永远不开 PR，只出报告；附 issue 草稿给人：\n\n", layerText(d.Conclusion.Layer))
		for _, k := range []string{"title", "body"} {
			if v, ok := d.Fix.Fields[k]; ok {
				fmt.Fprintf(&b, "- %s：`%v`\n", k, v)
			}
		}
	default:
		f := d.Fix
		fmt.Fprintf(&b, "提出修法（由修复插件 `%s` 落地，开 PR 等人审，永不自动合并）：\n\n", f.Plugin)
		fmt.Fprintf(&b, "- 操作：`%s`\n", f.Op)
		if f.File != "" {
			fmt.Fprintf(&b, "- 文件：`%s`\n", f.File)
		}
		if f.Path != "" {
			fmt.Fprintf(&b, "- 位置：`%s`\n", f.Path)
		}
		if f.Value != nil {
			fmt.Fprintf(&b, "- 新值：`%v`\n", f.Value)
		}
		if len(f.Fields) > 0 {
			keys := make([]string, 0, len(f.Fields))
			for k := range f.Fields {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Fprintf(&b, "- %s：`%v`\n", k, f.Fields[k])
			}
		}
		if len(f.NeedsHuman) > 0 {
			fmt.Fprintf(&b, "- 需要人填：%s\n", strings.Join(f.NeedsHuman, "、"))
		}
		if d.By == "ai" {
			if d.ReportOnly {
				fmt.Fprintf(&b, "- 准确率闸门：**不放行**（%s）→ 即使在 PR 模式下也只出报告\n", orDash(d.Reason))
			} else {
				fmt.Fprintf(&b, "- 准确率闸门：放行（%s）\n", orDash(d.Reason))
			}
		}
	}
	if d != nil && len(d.Excludes) > 0 {
		fmt.Fprintf(&b, "- 排除的修法：%s\n", strings.Join(d.Excludes, "；"))
	}
	if d != nil && d.Verify != nil {
		v := d.Verify
		fmt.Fprintf(&b, "- 合并后怎么确认修好了：%s 以内，`%s` %s 持续 %s\n", v.Within, v.Query, v.Expect, orDefault(v.Hold, "1h"))
	}

	b.WriteString("\n## 为什么只出报告\n\n")
	b.WriteString("- 配置为 `mode: report-only`：平台只收症状、诊断（规则 + AI）、记录；不调用提案和修复插件，不开 PR、不写评论。对被观察的系统只读。\n")
	if d != nil && d.Reason != "" {
		fmt.Fprintf(&b, "- 诊断本身的说明：%s\n", d.Reason)
	}

	if run != nil {
		b.WriteString("\n## AI 调查过程\n\n")
		if run.Escalation != nil {
			writeEscalation(&b, run)
		}
		fmt.Fprintf(&b, "- 模型：%s；%d 轮，%d 次查询，%d 次下结论，格式错误 %d 次，用时 %s，费用 %s\n",
			orDash(d.Model), run.Turns, run.Queries, run.Attempts, run.ProtocolErrors, run.Duration.Round(time.Second), costText(run.CostUSD))
		if len(run.Votes) > 0 {
			fmt.Fprintf(&b, "- 多次诊断的类别：%s\n", strings.Join(run.Votes, "、"))
		}
		if len(run.RecheckFailures) > 0 {
			b.WriteString("- 复核没通过的声明：\n")
			for _, f := range run.RecheckFailures {
				fmt.Fprintf(&b, "  - 第 %d 次结论，假设 %d：`%s` 期望 `%s`，实际 %s\n", f.Attempt, f.Hypothesis, cell(f.Expr, 200), f.Expect, cell(f.Got, 200))
			}
		}
		if len(run.Recorded) > 0 {
			b.WriteString("- 执行过的查询（含复核）：\n")
			keys := make([]string, 0, len(run.Recorded))
			for k := range run.Recorded {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				rec := run.Recorded[k]
				fmt.Fprintf(&b, "  - `%s` → %s\n", cell(k, 300), cell(valueText(contract.Evidence{Value: rec.Value, Text: rec.Text}), 200))
			}
		}
		if len(run.Removed) > 0 {
			fmt.Fprintf(&b, "- 净化器从数据里删掉了 %d 行像指令的文字（见 .ai.json）\n", len(run.Removed))
		}
		b.WriteString("- 完整记录（每轮回复与平台反馈）：同目录的 `" + inc.ID + ".ai.json`\n")
	}

	b.WriteString("\n## 请人标注\n\n诊断对不对？在经验库这个事件的 outcome 文件里填 `human: correct | incorrect`（准确率闸门只统计标注过的样本）。\n")
	return b.String()
}

func byText(d *contract.Diagnosis) string {
	switch d.By {
	case "rule":
		if d.Rule != "" {
			return "规则 `" + d.Rule + "`"
		}
		return "规则（没有命中）"
	case "ai":
		return "AI（" + orDash(d.Model) + "）"
	}
	return orDash(d.By)
}

func layerText(l contract.Layer) string {
	switch l {
	case contract.L0NoFix:
		return "L0 不修 / 外部原因"
	case contract.L1Config:
		return "L1 资源与配置"
	case contract.L2Spec:
		return "L2 规格"
	case contract.L3Code:
		return "L3 代码"
	}
	return string(l)
}

func targetText(t contract.Target) string {
	var parts []string
	if t.Kind != "" {
		parts = append(parts, t.Kind)
	}
	for _, p := range []string{t.Namespace, t.Name, t.API} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "（未知）"
	}
	return strings.Join(parts, " / ")
}

func valueText(e contract.Evidence) string {
	var parts []string
	if e.Value != nil {
		parts = append(parts, strconv.FormatFloat(*e.Value, 'g', 6, 64))
	}
	if e.Text != "" {
		parts = append(parts, strings.ReplaceAll(e.Text, "\n", "; "))
	}
	if len(parts) == 0 {
		return "（空）"
	}
	return strings.Join(parts, " ")
}

// cell: one Markdown table cell / inline code span (no newlines, no pipes, bounded length).
func cell(s string, n int) string {
	s = strings.NewReplacer("\n", " ", "|", "\\|", "`", "'").Replace(s)
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// writeMitigation: the mitigation that would be proposed first (design §6.7).
func writeMitigation(b *strings.Builder, d *contract.Diagnosis) {
	m := d.Mitigation
	f := m.Fix
	b.WriteString("**第一步：止血**（先恢复服务，不关闭事件；最好的结果是「止血」，不会记为「修好」）\n\n")
	fmt.Fprintf(b, "- 操作：`%s/%s`", f.Plugin, f.Op)
	if len(f.Fields) > 0 {
		keys := make([]string, 0, len(f.Fields))
		for k := range f.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%v", k, f.Fields[k]))
		}
		fmt.Fprintf(b, "（%s）", strings.Join(parts, "，"))
	}
	b.WriteString("\n")
	if m.Why != "" {
		fmt.Fprintf(b, "- 理由：%s\n", m.Why)
	}
	switch {
	case d.Conclusion == nil || d.Conclusion.Layer == contract.L0NoFix:
		b.WriteString("- 不会提出：外部原因 / 没有结论时不止血\n")
	case m.ReportOnly:
		fmt.Fprintf(b, "- 止血闸门：**不放行**（%s）→ 即使在 PR 模式下也不开止血 PR\n", orDash(m.Reason))
	default:
		if m.Reason != "" {
			fmt.Fprintf(b, "- 止血闸门：放行（%s）\n", m.Reason)
		}
		b.WriteString("- PR 模式下：先开这个止血 PR（人审后合并），上线后按短窗口确认\n")
	}
	if v := m.Verify; v != nil {
		fmt.Fprintf(b, "- 怎么确认止血有效：%s 以内，`%s` %s 持续 %s\n", orDefault(v.Within, "2h"), v.Query, v.Expect, orDefault(v.Hold, "15m"))
	} else {
		b.WriteString("- 怎么确认止血有效：用配置 `verify.mitigation` 的默认条件（没有配置 → 不开止血 PR）\n")
	}
	b.WriteString("\n")
}

// writeEscalation: both runs when the primary model's outcome matched ai.escalate.when (design §4.2).
func writeEscalation(b *strings.Builder, run *ai.Run) {
	x := run.Escalation
	b.WriteString("### 升级到第二个模型\n\n")
	primary := run
	if x.Primary != nil {
		primary = x.Primary
	}
	fmt.Fprintf(b, "- 主模型 %s：%s（%d 轮，%d 次查询，复核不成立 %d 条，费用 %s）\n", orDash(x.From), runConclusion(primary),
		primary.Turns, primary.Queries, len(primary.RecheckFailures), costText(primary.CostUSD))
	fmt.Fprintf(b, "- 为什么升级（`%s`）：%s\n", x.Trigger, x.Reason)
	if x.Skipped != "" {
		fmt.Fprintf(b, "- 升级模型 %s：**没有用上**——%s（费用 %s）。下面的诊断是主模型的。\n\n", orDash(x.To), x.Skipped, costText(x.CostUSD))
		return
	}
	fmt.Fprintf(b, "- 升级模型 %s：%s（费用 %s）。**采用升级模型的诊断**；它在准确率闸门里按模型 %s 单独计样本。\n",
		orDash(x.To), runConclusion(run), costText(x.CostUSD), orDash(x.To))
	fmt.Fprintf(b, "- 合计费用：%s。主模型的完整记录在 .ai.json 的 `escalation.primary`。\n\n", costText(primary.CostUSD+x.CostUSD))
	b.WriteString("升级模型的调查：\n\n")
}

func escalationOf(r *ai.Run) *ai.Escalation {
	if r == nil {
		return nil
	}
	return r.Escalation
}

// runConclusion: one run's verdict in a few words.
func runConclusion(r *ai.Run) string {
	d := r.Diagnosis
	if c := d.Conclusion; c != nil {
		return fmt.Sprintf("结论 `%s`（%s），自报置信度 %.2f：%s", c.Category, c.Layer, c.Confidence, cell(c.Cause, 200))
	}
	return "没有结论：" + cell(orDash(d.Reason), 200)
}

func costText(usd float64) string {
	if usd == 0 {
		return "$0（本地模型或未报告）"
	}
	return fmt.Sprintf("$%.4f", usd)
}
