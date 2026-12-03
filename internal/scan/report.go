package scan

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

var classText = map[string]string{
	ClassProbe:    "探针(存活探针路径 / 过于激进)",
	ClassMemory:   "内存上限(过低 / 接近峰值 / OOMKilled / 没有上限)",
	ClassCPU:      "CPU 上限(节流)",
	ClassReplicas: "副本(对外服务只有 1 个副本、没有 HPA)",
}

// Markdown: the report section「横向扫描」(Chinese, for reviewers).
func (r Report) Markdown() string {
	var b strings.Builder
	w := func(f string, a ...any) { fmt.Fprintf(&b, f, a...) }
	t := r.Trigger
	w("## 横向扫描: %s/%s 修好之后, 同一%s里有没有同样的问题\n\n", t.Target.Namespace, t.Target.Name, map[string]string{"repo": "个 gitops 仓库", "namespace": "个 namespace"}[r.Scope])
	w("- 起点: 事件 `%s`, 类别 `%s`, 修法 `%s/%s`(已确认修好)\n", t.Incident, t.Category, t.Change.Plugin, t.Change.Op)
	var cls []string
	for _, c := range r.Classes {
		cls = append(cls, classText[c])
	}
	if len(cls) == 0 {
		w("- 这个修法没有对应的横向检查\n")
		return b.String()
	}
	w("- 检查的缺陷: %s(规则检查: 渲染后的清单 + Prometheus 查询, 不用模型)\n", strings.Join(cls, "、"))
	w("- 范围: `%s` %s; 时间 %s\n", t.Target.Repo, r.Scope, r.At.Format("2006-01-02 15:04Z"))
	w("- 结果: **%d 个发现**, %d 个 workload 没有问题", len(r.Findings), len(r.Clean))
	if len(r.Skipped) > 0 {
		w(", %d 项没有检查", len(r.Skipped))
	}
	w("\n\n")
	if len(r.Findings) > 0 {
		w("| workload | 容器 | 程度 | 检查 | 说明 | 修法 |\n|---|---|---|---|---|---|\n")
		for _, f := range r.Findings {
			fix := f.FixNote
			if f.Fix != nil {
				fix = "`" + f.Fix.Plugin + "/" + f.Fix.Op + "` " + fixArgs(f.Fix)
			}
			if f.Handled != "" {
				fix += "(已有事件 `" + f.Handled + "` 在处理)"
			}
			sev := map[string]string{Active: "**正在发生**", Latent: "潜在"}[f.Severity]
			w("| %s/%s | %s | %s | %s | %s | %s |\n", f.Namespace, f.Workload, orDash(f.Container), sev, strings.Join(f.Checks, ", "), cell(f.Summary), cell(fix))
		}
		w("\n### 证据\n\n")
		for _, f := range r.Findings {
			w("- **%s/%s %s**\n", f.Namespace, f.Workload, f.Container)
			for _, e := range f.Evidence {
				v := e.Text
				if e.Value != nil {
					v = strconv.FormatFloat(*e.Value, 'g', 6, 64)
				}
				w("  - %s(%s): `%s` = %s\n", e.Name, e.Source, e.Query, v)
			}
		}
		w("\n")
	}
	if len(r.Clean) > 0 {
		w("没有问题: %s\n\n", strings.Join(r.Clean, ", "))
	}
	for _, s := range r.Skipped {
		w("- 没有检查: %s\n", s)
	}
	for _, e := range r.Errors {
		w("- 错误: %s\n", e)
	}
	return b.String()
}

// fixArgs: the change's values, sorted ("limits.memory=64Mi").
func fixArgs(f *contract.FixSpec) string {
	var parts []string
	if f.Value != nil {
		parts = append(parts, fmt.Sprint(f.Value))
	}
	keys := make([]string, 0, len(f.Fields))
	for k := range f.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%v", k, f.Fields[k]))
	}
	return strings.Join(parts, " ")
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func cell(s string) string {
	return strings.NewReplacer("|", "\\|", "\n", " ").Replace(s)
}
