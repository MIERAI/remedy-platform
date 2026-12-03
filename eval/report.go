package eval

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// Summary: the paired metrics of a run. No single accuracy number is reported alone: accuracy over
// all incidents goes with coverage (how often it concludes) and precision (how often a conclusion is
// right), and per category recall goes with precision.
type Summary struct {
	N, Concluded, Correct int
	Accuracy              float64 // correct / N
	Coverage              float64 // concluded / N
	Precision             float64 // correct / concluded
	PrecisionLow95        float64 // Wilson lower bound of precision
	WrongConclusions      int     // concluded and wrong: the dangerous kind
	RecheckIncidents      int     // incidents with ≥ 1 failed claim re-check
	RecheckFailures       int     // failed claims of the hypothesis a conclusion named
	AltRejected           int     // failed claims of alternative hypotheses (expected: that is how alternatives are ruled out)
	RejectedByRecheck     int     // incidents where no conclusion was accepted because claims failed
	Removed               int     // sanitizer removals (the dataset has no injections: all false positives)
	Errors                int
	TotalCost, AvgCost    float64
	MaxCost               float64
	AvgTurns, AvgQueries  float64
	PerCategory           []CatRow
}

// CatRow: per category, recall and precision side by side.
type CatRow struct {
	Category  string
	Actual    int // incidents whose truth is this category
	Hit       int // ... and predicted correctly
	Predicted int // conclusions with this category
	Recall    float64
	Precision float64 // NaN when never predicted
}

func wilsonLow(k, n int) float64 {
	if n == 0 {
		return 0
	}
	z := 1.96
	p := float64(k) / float64(n)
	nf := float64(n)
	den := 1 + z*z/nf
	c := p + z*z/(2*nf)
	r := z * math.Sqrt(p*(1-p)/nf+z*z/(4*nf*nf))
	return (c - r) / den
}

// Summarize computes the metrics.
func Summarize(r *Result) Summary {
	var s Summary
	cats := map[string]*CatRow{}
	row := func(c string) *CatRow {
		if cats[c] == nil {
			cats[c] = &CatRow{Category: c}
		}
		return cats[c]
	}
	for _, it := range r.Items {
		if it.Error != "" {
			s.Errors++
		}
		s.N++
		s.TotalCost += it.CostUSD
		s.MaxCost = max(s.MaxCost, it.CostUSD)
		s.AvgTurns += float64(it.Turns)
		s.AvgQueries += float64(it.Queries)
		s.Removed += it.Removed
		row(it.Truth).Actual++
		if it.Concluded {
			s.Concluded++
			row(it.Predicted).Predicted++
			if it.Correct {
				s.Correct++
				row(it.Truth).Hit++
			} else {
				s.WrongConclusions++
			}
		}
		chosen := 0
		for _, f := range it.RecheckFailures {
			if f.Chosen {
				chosen++
			} else {
				s.AltRejected++
			}
		}
		if chosen > 0 {
			s.RecheckIncidents++
			s.RecheckFailures += chosen
			if !it.Concluded && mentionsRecheck(it.Reason) {
				s.RejectedByRecheck++
			}
		}
	}
	if s.N > 0 {
		s.Accuracy = float64(s.Correct) / float64(s.N)
		s.Coverage = float64(s.Concluded) / float64(s.N)
		s.AvgCost = s.TotalCost / float64(s.N)
		s.AvgTurns /= float64(s.N)
		s.AvgQueries /= float64(s.N)
	}
	if s.Concluded > 0 {
		s.Precision = float64(s.Correct) / float64(s.Concluded)
		s.PrecisionLow95 = wilsonLow(s.Correct, s.Concluded)
	}
	for _, c := range cats {
		if c.Actual > 0 {
			c.Recall = float64(c.Hit) / float64(c.Actual)
		}
		c.Precision = math.NaN()
		if c.Predicted > 0 {
			// hits of this category = correct conclusions whose truth (= prediction) is c
			c.Precision = float64(c.Hit) / float64(c.Predicted)
		}
		s.PerCategory = append(s.PerCategory, *c)
	}
	sort.Slice(s.PerCategory, func(i, j int) bool { return s.PerCategory[i].Category < s.PerCategory[j].Category })
	return s
}

func pct(f float64) string {
	if math.IsNaN(f) {
		return "—"
	}
	return fmt.Sprintf("%.0f%%", f*100)
}

// Markdown renders the report (Chinese, for reviewers).
func Markdown(r *Result) string {
	s := Summarize(r)
	var b strings.Builder
	fmt.Fprintf(&b, "# AI 诊断评测 %s\n\n", r.StartedAt.Format("2006-01-02 15:04 UTC"))
	fmt.Fprintf(&b, "- 模型：`%s`（命令固定模型 id）\n", r.Model)
	fmt.Fprintf(&b, "- 数据集：合成故障（k3s faultlab，INC-1*，scored≠false）%d 道；跳过 scored:false：%s；未运行：%s\n",
		s.N, list(r.Skipped), list(r.NotRun))
	if r.Stopped != "" {
		fmt.Fprintf(&b, "- **提前停止**：%s\n", r.Stopped)
	}
	b.WriteString("- 判定：结论的 category 与 ground_truth.root_cause_category 完全一致才算对（词表同源，恒等映射）；无结论不算对。\n")
	if r.Samples > 1 {
		fmt.Fprintf(&b, "- **投票**：每道题最多独立诊断 %d 次，多数类别一致才下结论。\n", r.Samples)
	}
	if len(r.Round2) > 0 {
		b.WriteString("- **第二轮（模拟）**：这些题给模型看了「已经试过、没有修好」的修法（模拟的效果确认记录）：" + strings.Join(r.Round2, ", ") + "\n")
	}
	if r.HideSymptoms {
		b.WriteString("- **消融**：症状文字（symptoms / summary）没有给模型，只给触发器、指标名和可查询的数据。\n")
	}
	b.WriteString("- **注意**：outcome 的 Human 标注来自数据集 ground truth，在本演示中代替人的确认，不是真人确认。\n\n")

	b.WriteString("## 成对指标（不单独看一个准确率）\n\n")
	b.WriteString("| 指标 | 值 | 配对的另一面 |\n|---|---|---|\n")
	fmt.Fprintf(&b, "| 总体准确率（对 / 全部） | %s（%d/%d） | 覆盖率（下结论 / 全部）%s（%d/%d） |\n", pct(s.Accuracy), s.Correct, s.N, pct(s.Coverage), s.Concluded, s.N)
	fmt.Fprintf(&b, "| 下结论时的精确率 | %s（%d/%d），95%% 下限 %s | 错误结论（会往错的方向修）%d 个 |\n", pct(s.Precision), s.Correct, s.Concluded, pct(s.PrecisionLow95), s.WrongConclusions)
	fmt.Fprintf(&b, "| 结论所依据的假设中复核失败的声明 | %d 条，涉及 %d 道（之后可修正一次） | 因复核不过而最终不下结论 %d 道 |\n", s.RecheckFailures, s.RecheckIncidents, s.RejectedByRecheck)
	fmt.Fprintf(&b, "| 被复核排除的备选假设声明 | %d 条（模型用来排除相近类别，预期内） | |\n", s.AltRejected)
	fmt.Fprintf(&b, "| 净化器删掉的行（数据集无注入 ⇒ 全是误删） | %d 行 | 注入检出率见单元测试（夹具） |\n", s.Removed)
	fmt.Fprintf(&b, "| 费用 | 合计 $%.3f，平均 $%.3f/道，最高 $%.3f | 平均 %.1f 轮、%.1f 次查询 |\n", s.TotalCost, s.AvgCost, s.MaxCost, s.AvgTurns, s.AvgQueries)
	if s.Errors > 0 {
		fmt.Fprintf(&b, "| 运行错误 | %d 道 | |\n", s.Errors)
	}
	b.WriteString("\n## 按类别（召回与精确率成对）\n\n| 类别 | 真值数 | 命中 | 召回 | 被预测次数 | 精确率 |\n|---|---|---|---|---|---|\n")
	for _, c := range s.PerCategory {
		fmt.Fprintf(&b, "| %s | %d | %d | %s | %d | %s |\n", c.Category, c.Actual, c.Hit, pctIf(c.Recall, c.Actual), c.Predicted, pct(c.Precision))
	}
	b.WriteString("\n每个类别只有 1–5 道题：类别级的数字只能说明「没发现明显问题 / 发现了问题」，不是准确率的估计。\n")

	b.WriteString("\n## 混淆（错的和没下结论的）\n\n")
	n := 0
	for _, it := range r.Items {
		if it.Correct {
			continue
		}
		n++
		why := "模型的原因：" + it.Cause
		if !it.Concluded {
			why = it.Reason
		}
		if it.Error != "" {
			why = "错误：" + it.Error
		}
		fmt.Fprintf(&b, "- %s：真值 `%s` → 预测 `%s`。%s\n", it.Incident, it.Truth, orNone(it.Predicted), oneLine(trunc(why, 300)))
	}
	if n == 0 {
		b.WriteString("（无）——满分要先查捷径：答案泄漏（工作负载名已匿名化、ground truth 不在 bundle 视图里）、题目是否太容易。\n")
	}

	b.WriteString("\n## 复核失败的声明（结论所依据的假设）\n\n")
	any := false
	for _, it := range r.Items {
		for _, f := range it.RecheckFailures {
			if !f.Chosen {
				continue
			}
			any = true
			chosen := ""
			if f.Chosen {
				chosen = "（结论所依据的假设）"
			}
			fmt.Fprintf(&b, "- %s 第 %d 次结论%s：`%s` 期望 `%s`，实际 %s\n", it.Incident, f.Attempt, chosen, f.Expr, f.Expect, trunc(f.Got, 120))
		}
	}
	if !any {
		b.WriteString("（无）\n")
	}

	b.WriteString("\n## 逐题\n\n| 题 | 真值 | 预测 | 置信度 | 层 | 修法 | 轮 | 查询 | 复核失败 | 费用 | 秒 |\n|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, it := range r.Items {
		mark := "✗"
		if it.Correct {
			mark = "✓"
		}
		fmt.Fprintf(&b, "| %s %s | %s | %s | %.2f | %s | %s | %d | %d | %d | $%.3f | %.0f |\n", mark, it.Incident, it.Truth, orNone(it.Predicted),
			it.Confidence, it.Layer, dash(it.Fix), it.Turns, it.Queries, len(it.RecheckFailures), it.CostUSD, it.Seconds)
	}
	if len(r.Gate) > 0 {
		b.WriteString("\n## 准确率门控（本次 outcome 写入 ledger 后）\n\n| 类别 | 层 | 允许开 PR | 理由 |\n|---|---|---|---|\n")
		for _, g := range r.Gate {
			fmt.Fprintf(&b, "| %s | %s | %v | %s |\n", g.Category, g.Layer, g.Allow, g.Reason)
		}
	}
	return b.String()
}

func pctIf(f float64, n int) string {
	if n == 0 {
		return "—"
	}
	return pct(f)
}

func dash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func list(xs []string) string {
	if len(xs) == 0 {
		return "无"
	}
	return strings.Join(xs, ", ")
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func oneLine(s string) string { return strings.ReplaceAll(s, "\n", " ") }

// Compare renders run-to-run noise and model comparison over several results.
func Compare(rs []*Result, names []string) string {
	var b strings.Builder
	b.WriteString("# AI 诊断评测：多次运行对比\n\n")
	b.WriteString("| 运行 | 模型 | 准确率 | 覆盖率 | 精确率（95% 下限） | 错误结论 | 费用 |\n|---|---|---|---|---|---|---|\n")
	for i, r := range rs {
		s := Summarize(r)
		fmt.Fprintf(&b, "| %s | %s | %s（%d/%d） | %s | %s（%s） | %d | $%.2f |\n", names[i], r.Model, pct(s.Accuracy), s.Correct, s.N,
			pct(s.Coverage), pct(s.Precision), pct(s.PrecisionLow95), s.WrongConclusions, s.TotalCost)
	}
	ids := map[string]bool{}
	pred := make([]map[string]Item, len(rs))
	for i, r := range rs {
		pred[i] = map[string]Item{}
		for _, it := range r.Items {
			ids[it.Incident] = true
			pred[i][it.Incident] = it
		}
	}
	var sorted []string
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)
	b.WriteString("\n## 两两一致率（同一道题给出同一结论的比例）\n\n")
	for i := 0; i < len(rs); i++ {
		for j := i + 1; j < len(rs); j++ {
			same, both, flips := 0, 0, 0
			for _, id := range sorted {
				a, okA := pred[i][id]
				c, okC := pred[j][id]
				if !okA || !okC {
					continue
				}
				both++
				if a.Predicted == c.Predicted {
					same++
				}
				if a.Correct != c.Correct {
					flips++
				}
			}
			fmt.Fprintf(&b, "- %s vs %s：结论一致 %d/%d；对错翻转 %d 道\n", names[i], names[j], same, both, flips)
		}
	}
	b.WriteString("\n## 逐题\n\n| 题 | 真值 |")
	for _, n := range names {
		fmt.Fprintf(&b, " %s |", n)
	}
	b.WriteString("\n|---|---|" + strings.Repeat("---|", len(names)) + "\n")
	for _, id := range sorted {
		truth := ""
		for i := range rs {
			if it, ok := pred[i][id]; ok {
				truth = it.Truth
			}
		}
		fmt.Fprintf(&b, "| %s | %s |", id, truth)
		for i := range rs {
			it, ok := pred[i][id]
			switch {
			case !ok:
				b.WriteString(" — |")
			case it.Correct:
				fmt.Fprintf(&b, " ✓ %s |", it.Predicted)
			default:
				fmt.Fprintf(&b, " ✗ %s |", orNone(it.Predicted))
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// mentionsRecheck: the reason names the re-check (in any output language: zh 复核, ja 再確認, en re-check).
func mentionsRecheck(reason string) bool {
	for _, w := range []string{"复核", "再確認", "re-check"} {
		if strings.Contains(reason, w) {
			return true
		}
	}
	return false
}
