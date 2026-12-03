package propose

import (
	"fmt"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Footer: the last line of every PR body.
const Footer = "由 remedy-platform 生成。永远不会自动合并。"

// BodyInput: what the PR body needs besides the proposal.
type BodyInput struct {
	Symptom    contract.Symptom
	FixSummary string     // the fixer plugin's one-line summary (business language)
	Rejection  *Rejection // an earlier rejection of the same proposal id (proposed again: evidence changed)
}

var symptomKinds = map[string]string{
	"latency-burn":      "延迟的 SLO 错误预算消耗过快",
	"availability-burn": "可用性的 SLO 错误预算消耗过快",
	"data-anomaly":      "数据异常(出现了预期以外的值)",
	"write-rejected":    "写入被数据库拒绝",
	"output-violation":  "输出违反了约束",
	"probe-failure":     "外部探测失败",
	"custom":            "其他症状",
}

var layerNames = map[contract.Layer]string{
	contract.L0NoFix:   "L0 不修",
	contract.L1Config:  "L1 资源与配置",
	contract.L2Spec:    "L2 规格(设计书)",
	contract.L3Code:    "L3 代码",
	contract.L4Factory: "L4 工厂 / 模式",
}

var layerWhy = map[contract.Layer]string{
	contract.L1Config:  "原因在资源或配置,规格本身没有问题;修在配置里,只影响这一个服务。",
	contract.L2Spec:    "原因是规格(设计书)里的假设和实际不符。改规格之后,工厂重新生成实现和测试,这个 API 以后一直受益;能修在 L2 的不修在 L1。",
	contract.L3Code:    "规格是对的,实现在规格以外的地方有错;修在代码里,并补一个会失败的测试。",
	contract.L4Factory: "这是一类问题的通用解法,应该修在工厂里,所有 API 一起受益。",
}

// knownExcludes: business-language explanations of commonly excluded fixes.
var knownExcludes = map[string]string{
	"L1-scale-out":   "加副本 / 加资源(L1):瓶颈不在 CPU 和内存,加机器不会变快,还会把问题藏起来",
	"L1-more-memory": "加内存(L1):内存不是瓶颈",
	"L1-timeout":     "调长超时(L1):只是让等待更久,原因还在",
	"L3-code":        "改代码(L3):规格里的假设先要改对,代码由工厂按规格重新生成",
	"L2-spec":        "改规格(L2):规格没有问题",
	"data-cleanup":   "清理数据:数据本身是合法的业务数据",
	"L0-ignore":      "不修(L0):原因在系统自身,不是外部原因",
}

// Title: one line, Chinese. A gitops fix names the namespace too: the same workload exists in every
// environment and the fix changes only one.
func Title(p contract.Proposal) string {
	name := TargetName(p.Target)
	if p.Change.Plugin == "gitops" && p.Target.Namespace != "" && p.Target.API == "" {
		name = p.Target.Namespace + "/" + name
	}
	if p.Track == contract.TrackMitigation {
		return fmt.Sprintf("[remedy] 止血 %s: %s", name, ChangeText(p.Change))
	}
	return fmt.Sprintf("[remedy] %s: %s", name, ChangeText(p.Change))
}

// gitopsResourceKeys / gitopsProbeKeys: the Fields of the gitops ops, in display order.
var (
	gitopsResourceKeys = []string{"limits.cpu", "limits.memory", "requests.cpu", "requests.memory"}
	gitopsProbeKeys    = []struct{ key, name string }{{"path", "path"}, {"port", "port"},
		{"initial_delay_seconds", "initialDelaySeconds"}, {"period_seconds", "periodSeconds"},
		{"timeout_seconds", "timeoutSeconds"}, {"failure_threshold", "failureThreshold"}}
	probeNames = map[string]string{"liveness": "存活(liveness)", "readiness": "就绪(readiness)", "startup": "启动(startup)"}
)

// ChangeText: what the change does, in business language.
func ChangeText(c contract.FixSpec) string {
	f := func(k string) string {
		if v, ok := c.Fields[k]; ok && v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
		return ""
	}
	switch c.Op {
	case "set":
		return fmt.Sprintf("把 %s 改成 %v", c.Path, c.Value)
	case "set-load":
		var parts []string
		if q := f("qps"); q != "" {
			parts = append(parts, "QPS "+q)
		}
		if p := f("p99_seconds"); p != "" {
			parts = append(parts, "p99 "+p+"s")
		}
		return "在设计书里写明 负载(" + strings.Join(parts, ",") + ")"
	case "append-example":
		return "加一个例子(结果待人确认)"
	case "add-rule":
		return "加一条业务规则(" + f("constraint") + ",内容待人确认)"
	case "set-resources":
		var parts []string
		for _, k := range gitopsResourceKeys {
			if v := f(k); v != "" {
				parts = append(parts, k+" "+v)
			}
		}
		who := "容器"
		if c := f("container"); c != "" {
			who = "容器 " + c + " "
		}
		return "调整" + who + "的资源(" + strings.Join(parts, ",") + ")"
	case "set-probe":
		var parts []string
		for _, k := range gitopsProbeKeys {
			if v := f(k.key); v != "" {
				parts = append(parts, k.name+" "+v)
			}
		}
		probe := probeNames[f("probe")]
		if probe == "" {
			probe = f("probe")
		}
		return "调整" + probe + "探针(" + strings.Join(parts, ",") + ")"
	case "set-replicas":
		return fmt.Sprintf("副本数改成 %v", c.Value)
	case "rollback":
		who := ""
		if c := f("container"); c != "" {
			who = "容器 " + c + " 的"
		}
		if from, to := f("from"), f("to"); from != "" && to != "" {
			return fmt.Sprintf("回滚%s镜像(%s → %s)", who, from, to)
		}
		return "回滚" + who + "镜像到上一个版本"
	case "scale-out":
		return fmt.Sprintf("副本数增加 %s", f("by"))
	case "add-domain-value":
		v := f("value")
		if v == "" {
			v = "新的值"
		}
		return fmt.Sprintf("映射加值 %s(%s.%s,含义待人确认)", v, f("table"), f("column"))
	default:
		s := c.Op
		if c.Path != "" {
			s += " " + c.Path
		}
		return s
	}
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

func fmtValue(e contract.Evidence) string {
	if e.Value != nil {
		s := fmt.Sprintf("%.4f", *e.Value)
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
		if s == "-0" {
			s = "0"
		}
		return s
	}
	if e.Text != "" {
		return e.Text
	}
	return "—"
}

// cell: safe inside a Markdown table cell.
func cell(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	if s == "" {
		return "—"
	}
	return s
}

func code(s string) string {
	if s == "" {
		return "—"
	}
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	if strings.Contains(s, "`") {
		return "`` " + s + " ``"
	}
	return "`" + s + "`"
}

// EvidenceTable: the evidence as a Markdown table.
func EvidenceTable(ev []contract.Evidence) string {
	if len(ev) == 0 {
		return "(没有证据)\n"
	}
	var b strings.Builder
	b.WriteString("| 证据 | 值 | 窗口 | 来源 | 查询 | 时间 |\n|---|---|---|---|---|---|\n")
	for _, e := range ev {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", cell(e.Name), cell(fmtValue(e)), cell(e.Window), cell(e.Source), code(e.Query), fmtTime(e.At))
	}
	return b.String()
}

// DiagnosedBy: who diagnosed, in one line.
func DiagnosedBy(d contract.DiagnosisRef) string {
	switch d.By {
	case "rule":
		return fmt.Sprintf("规则 `%s`(确定性的规则,没有用 AI)", d.Rule)
	case "ai":
		s := fmt.Sprintf("AI 模型 `%s`", d.Model)
		if d.Confidence > 0 {
			s += fmt.Sprintf(",置信度 %.2f", d.Confidence)
		}
		return s + "(AI 给的每条证据都由平台重新查询复核,对不上的假设作废)"
	case "human":
		return "人"
	default:
		if d.By == "" {
			return "未知"
		}
		return d.By
	}
}

// writeWhat: the "发生了什么" section.
func writeWhat(b *strings.Builder, p contract.Proposal, in BodyInput) {
	w := func(format string, a ...any) { fmt.Fprintf(b, format, a...) }
	w("## 发生了什么\n\n")
	s := in.Symptom
	kind := symptomKinds[s.Kind]
	if kind == "" {
		kind = s.Kind
	}
	w("- 症状:%s", kind)
	if s.Summary != "" {
		w(" — %s", strings.TrimSpace(s.Summary))
	}
	w("\n- 对象:%s", code(TargetName(p.Target)))
	if p.Target.Namespace != "" {
		w("(namespace %s)", code(p.Target.Namespace))
	}
	w("\n- 开始时间:%s\n", fmtTime(s.StartsAt))
	w("- 事件:%s,提案:%s\n\n", code(p.Incident), code(p.ID))
}

// Body: the PR description (Chinese, four fixed sections + checklist + footer). A mitigation has its
// own body (MitigationBody).
func Body(p contract.Proposal, in BodyInput) string {
	if p.Track == contract.TrackMitigation {
		return MitigationBody(p, in)
	}
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }

	writeWhat(&b, p, in)

	w("## 为什么是这个原因(证据)\n\n")
	w("原因:%s\n\n", strings.TrimSpace(p.Cause))
	b.WriteString(EvidenceTable(p.Evidence))
	w("\n诊断:%s。\n\n", DiagnosedBy(p.Diagnosis))

	w("## 为什么修在这一层(排除了哪些修法)\n\n")
	ln := layerNames[p.Layer]
	if ln == "" {
		ln = string(p.Layer)
	}
	w("修复层:**%s**。%s\n\n", ln, layerWhy[p.Layer])
	w("改动:%s", ChangeText(p.Change))
	if p.Change.File != "" {
		w("(%s)", code(p.Change.File))
	}
	w("\n")
	if in.FixSummary != "" {
		w("\n> %s\n", strings.TrimSpace(in.FixSummary))
	}
	w("\n排除的修法:\n\n")
	if len(p.ExcludedFixes) == 0 {
		w("- (诊断没有列出要排除的修法)\n")
	}
	for _, x := range p.ExcludedFixes {
		if why, ok := knownExcludes[x]; ok {
			w("- %s — %s\n", code(x), why)
		} else {
			w("- %s\n", code(x))
		}
	}
	w("\n")

	w("## 合并后怎么确认修好了\n\n")
	if v := p.Verify; v != nil {
		hold := v.Hold
		if hold == "" {
			hold = "1h"
		}
		w("- 查询(%s):%s\n", cell(v.Source), code(v.Query))
		w("- 期望:%s,并且连续保持 %s\n", code(v.Expect), hold)
		if c := v.Cause; c != nil {
			w("- 原因信号(%s):%s,期望 %s。症状消失但原因信号还在 → 记为「止血」,重新诊断\n", cell(c.Source), code(c.Query), code(c.Expect))
		}
		if v.Mitigation {
			w("- **这个修法只是止血**(例如调大内存上限给泄漏争取时间):最好的结果是「止血」,不会记为「修好」;症状稳定后会重新诊断根因\n")
		}
		w("- 期限:上线后 %s 以内。期限内没有达到 → 记为「修法无效」,带着这次的结果重新诊断\n\n", v.Within)
	} else {
		w("这个提案没有自动的效果确认:合并上线后需要人确认症状是否消失。\n\n")
	}

	if len(p.NeedsHuman) > 0 {
		w("## 合并前必须由人填写\n\n")
		w("这些字段平台不会填(只有人知道正确的值),现在写的是 `待确认`。全部填好之前不要合并:\n\n")
		for _, f := range p.NeedsHuman {
			w("- [ ] %s\n", code(f))
		}
		w("\n")
	}
	if len(p.PreviousFixes) > 0 {
		w("## 之前无效的修法\n\n这个事件之前的修法合并上线后没有达到期望,这次换了修法:\n\n")
		for _, f := range p.PreviousFixes {
			w("- %s\n", code(f))
		}
		w("\n")
	}
	if r := in.Rejection; r != nil && r.Found {
		w("## 之前被拒绝过\n\n同一个提案在 %s 被拒绝,理由:「%s」。之后证据有了明显变化(超过 ±20%%),所以再提一次;如果理由仍然成立,请关闭并写明理由。\n\n",
			fmtTime(r.At), strings.TrimSpace(r.Reason))
	}
	w("---\n%s\n", Footer)
	return b.String()
}

// CommentBody: the evidence update posted on an already open PR (dedupe).
func CommentBody(p contract.Proposal, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**证据更新**(%s,事件 %s):症状又出现了,同一个提案的 PR 还开着,所以没有再开新的 PR。\n\n", fmtTime(now), code(p.Incident))
	b.WriteString(EvidenceTable(p.Evidence))
	fmt.Fprintf(&b, "\n---\n%s\n", Footer)
	return b.String()
}

// MitigationBody: the PR description of a mitigation (design §6.7): why mitigate now, that it is not
// the fix, how the platform confirms it restored service, and what happens to the root cause.
func MitigationBody(p contract.Proposal, in BodyInput) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	writeWhat(&b, p, in)

	w("## 为什么先止血\n\n")
	w("**这是止血, 不是根因修法。** 先让服务恢复, 再查根因(SRE 的做法: 先止血, 后根治)。合并上线后事件不会关闭, 平台接着处理根因。\n\n")
	if p.Why != "" {
		w("- 止血的理由:%s\n", strings.TrimSpace(p.Why))
	}
	w("- 诊断出的原因:%s(类别 %s", strings.TrimSpace(p.Cause), code(p.Category))
	if ln := layerNames[p.Layer]; ln != "" {
		w(",根因的修复层 %s", ln)
	}
	w(")\n- 诊断:%s\n\n", DiagnosedBy(p.Diagnosis))
	b.WriteString(EvidenceTable(p.Evidence))
	w("\n")

	w("## 改动\n\n%s\n", ChangeText(p.Change))
	if in.FixSummary != "" {
		w("\n> %s\n", strings.TrimSpace(in.FixSummary))
	}
	w("\n只改这一个环境; 修复插件只做白名单里的止血操作(回滚镜像 / 加副本 / 调大内存上限), 取值有上下限。\n\n")

	w("## 合并后怎么确认止血有效\n\n")
	if v := p.Verify; v != nil {
		hold := v.Hold
		if hold == "" {
			hold = "1h"
		}
		w("- 查询(%s):%s\n", cell(v.Source), code(v.Query))
		w("- 期望:%s,连续保持 %s,期限:上线后 %s 以内\n", code(v.Expect), hold, v.Within)
		w("- 达到 → 记为「止血」(mitigated),**永远不会记为「修好」**; 事件继续走根因: 平台按原来的诊断提根因修法, 根因在代码(L3)时出报告交给人\n")
		w("- 期限内没有达到 → 记为「止血无效」, 带着这次的结果重新诊断(上线时间对上了不等于是上线引起的)\n\n")
	}
	if r := in.Rejection; r != nil && r.Found {
		w("## 之前被拒绝过\n\n同一个止血提案在 %s 被拒绝,理由:「%s」。之后证据有了明显变化,所以再提一次。\n\n", fmtTime(r.At), strings.TrimSpace(r.Reason))
	}
	w("关闭这个 PR(不止血)也可以: 拒绝理由会被记住, 事件直接继续处理根因。\n\n")
	w("---\n%s\n", Footer)
	return b.String()
}
