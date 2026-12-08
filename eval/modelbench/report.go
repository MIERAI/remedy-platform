package modelbench

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// JSON renders the report.
func (rep *Report) JSON() ([]byte, error) { return json.MarshalIndent(rep, "", "  ") }

func f0(v float64) string {
	if v == 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f", v)
}

func f1(v float64) string {
	if v == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f", v)
}

func triple(s Stat, f func(float64) string) string {
	if s.N == 0 {
		return "-"
	}
	return fmt.Sprintf("%s (%s–%s)", f(s.Median), f(s.Min), f(s.Max))
}

// Markdown renders the report as Markdown tables. Cells are "median (min–max)".
func (rep *Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# 模型端点测速\n\n端点 `%s`，模型 `%s`，%s\n\n测速时的思考模式：%s\n\n", rep.Endpoint, rep.Model, rep.Started.Format("2006-01-02 15:04 UTC"), rep.Thinking)
	if len(rep.Speed) > 0 {
		b.WriteString("## 首字延迟与生成速度\n\n单元格为 中位数 (最小–最大)。生成速度 = 首字之后的 completion tokens / 秒；预填速度 = 输入 tokens / 首字延迟。\n\n")
		b.WriteString("| 场景 | 输入 tokens | 输出 tokens | 首字延迟 ms | 生成 tok/s | 预填 tok/s | 成功/总数 |\n|---|---|---|---|---|---|---|\n")
		for _, s := range rep.Speed {
			note := ""
			if s.Counted {
				note = " (无 usage, 按流片段计数)"
			}
			if s.Skipped != "" {
				note += " [" + s.Skipped + "]"
			}
			ok := fmt.Sprintf("%d/%d", s.Runs-s.Failed, s.Runs)
			if s.Error != "" {
				note += " 错误: " + s.Error
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s%s |\n", s.Name, triple(s.PromptTokens, f0), triple(s.CompTokens, f0),
				triple(s.TTFTms, f0), triple(s.GenTokPerSec, f1), triple(s.PrefillTPS, f0), ok, note)
		}
		b.WriteString("\n")
	}
	if len(rep.Think) > 0 {
		b.WriteString("## 能否关闭思考\n\n逐个试已知开关(服务端启动参数如 `--reasoning off` 无法探测，已跳过)。判定依据: usage 的 reasoning_tokens，其次是流里的 reasoning 字段 / `<think>`。\n\n")
		b.WriteString("| 开关 | 结果 | reasoning tokens | completion tokens | HTTP | 备注 |\n|---|---|---|---|---|---|\n")
		for _, t := range rep.Think {
			fmt.Fprintf(&b, "| `%s` | %s | %d | %d | %d | %s |\n", t.Switch, t.Verdict, t.Reasoning, t.CompToks, t.Status, strings.ReplaceAll(t.Note, "|", "/"))
		}
		if rep.OffSwitch != "" {
			fmt.Fprintf(&b, "\n结论: 可用 `%s` 关闭思考。\n", rep.OffSwitch)
		} else {
			b.WriteString("\n结论: 没有找到能关闭思考的请求参数(或默认就不思考)。\n")
		}
		b.WriteString("\n")
	}
	if len(rep.Concurrency) > 0 {
		b.WriteString("## 并发探测\n\n短提示词，每档同时发 N 个请求。增长 = 该档延迟中位数 / 1 并发的中位数。\n\n")
		b.WriteString("| 并发 | 成功 | 状态码 | 延迟 ms | 首字 ms | 增长 | Retry-After |\n|---|---|---|---|---|---|---|\n")
		for _, c := range rep.Concurrency {
			if c.Skipped != "" {
				fmt.Fprintf(&b, "| %d | - | - | - | - | - | %s |\n", c.Parallel, c.Skipped)
				continue
			}
			var sts []string
			for k, v := range c.Statuses {
				sts = append(sts, fmt.Sprintf("%s×%d", k, v))
			}
			sort.Strings(sts)
			ra := "-"
			if len(c.RetryAfters) > 0 {
				ra = strings.Join(c.RetryAfters, ",")
			}
			fmt.Fprintf(&b, "| %d | %d/%d | %s | %s | %s | %.2f× | %s |\n", c.Parallel, c.OK, c.Parallel, strings.Join(sts, " "),
				triple(c.LatencyMs, f0), triple(c.TTFTms, f0), c.Growth, ra)
		}
		b.WriteString("\n")
	}
	if c := rep.Cache; c != nil {
		b.WriteString("## 提示缓存提示\n\n同一个长请求连发两次(第二次首字应明显更快或 usage 报告 cached_tokens)。\n\n")
		if c.Skipped != "" {
			fmt.Fprintf(&b, "未完成: %s\n\n", c.Skipped)
		} else {
			fmt.Fprintf(&b, "| 输入 tokens | 第一次首字 ms | 第二次首字 ms | 比值 | 报告的 cached_tokens | 判断 |\n|---|---|---|---|---|---|\n| %d | %.0f | %.0f | %.2f | %d | %s |\n\n",
				c.PromptTokens, c.FirstTTFTms, c.SecondTTFT, c.Ratio, c.CachedTokens, c.Hint)
		}
	}
	fmt.Fprintf(&b, "## 用量\n\n共 %d 个请求(上限 %d)，约 %d tokens(上限 %d，输入+输出)。\n", rep.Requests, rep.RequestCap, rep.TotalTokens, rep.TokenCap)
	for _, n := range rep.Notes {
		fmt.Fprintf(&b, "\n注: %s\n", n)
	}
	return b.String()
}
