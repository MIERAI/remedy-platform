package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

func init() {
	register("diagnose", "用规则离线诊断一个案例(--case FILE), 输出 diagnosis/v1", runDiagnose)
}

func runDiagnose(args []string) error {
	return diagnoseCmd(args, os.Stdout, os.Stderr)
}

// diagnoseCmd: the diagnosis JSON goes to out (pipeable); the Chinese summary to summary.
func diagnoseCmd(args []string, out, summary io.Writer) error {
	fs := flag.NewFlagSet("diagnose", flag.ContinueOnError)
	casePath := fs.String("case", "", "案例文件(case/v1 JSON)")
	rules := fs.String("rules", "rules", "规则目录")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *casePath == "" {
		return errors.New("usage: remedy diagnose --case FILE [--rules DIR]")
	}
	set, err := rule.LoadDir(*rules)
	if err != nil {
		return err
	}
	c, err := diagnose.LoadCase(*casePath)
	if err != nil {
		return err
	}
	r := diagnose.RunCase(context.Background(), set, c)
	if r.Err != nil {
		return r.Err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(r.Diagnosis); err != nil {
		return err
	}
	fmt.Fprint(summary, summarize(r))
	return nil
}

func summarize(r diagnose.CaseResult) string {
	var b strings.Builder
	d := r.Diagnosis
	s := r.Case.Symptom
	fmt.Fprintf(&b, "症状: %s %s", s.Kind, targetName(s.Target))
	if s.Summary != "" {
		fmt.Fprintf(&b, "(%s)", s.Summary)
	}
	b.WriteString("\n")
	if d.Conclusion == nil {
		fmt.Fprintf(&b, "结论: 无。%s\n", d.Reason)
	} else {
		fmt.Fprintf(&b, "结论: %s [类别 %s, 修在 %s, 规则 %s]\n", d.Conclusion.Cause, d.Conclusion.Category, d.Conclusion.Layer, d.Rule)
		for _, h := range d.Hypotheses {
			for _, cl := range h.Claims {
				v := "无值"
				if cl.Evidence.Value != nil {
					v = fmt.Sprintf("%g", *cl.Evidence.Value)
				}
				mark := "✓"
				if !cl.Holds {
					mark = "·"
				}
				fmt.Fprintf(&b, "  %s %s = %s  %s\n", mark, cl.Evidence.Name, v, cl.Expect)
			}
		}
		if len(d.Excludes) > 0 {
			fmt.Fprintf(&b, "排除的修法: %s\n", strings.Join(d.Excludes, ", "))
		}
		if d.Fix != nil {
			fmt.Fprintf(&b, "修法: %s %s %s %s", d.Fix.Plugin, d.Fix.Op, d.Fix.File, d.Fix.Path)
			if d.Fix.Value != nil {
				fmt.Fprintf(&b, " = %v", d.Fix.Value)
			}
			if len(d.Fix.NeedsHuman) > 0 {
				fmt.Fprintf(&b, "(需要人填: %s)", strings.Join(d.Fix.NeedsHuman, ", "))
			}
			b.WriteString("\n")
		} else if d.Conclusion.Layer == contract.L0NoFix {
			b.WriteString("修法: 不修(L0), 记录; 症状消失后关闭\n")
		}
		if d.Verify != nil {
			fmt.Fprintf(&b, "效果确认: %s 以内, 持续 %s: %s %s\n", d.Verify.Within, orDefault(d.Verify.Hold, "1h"), d.Verify.Query, d.Verify.Expect)
		}
	}
	var others []string
	for _, rr := range r.Rules {
		if rr.Applicable && rr.Rule != d.Rule {
			state := "不命中: " + rr.Reason
			if rr.Matched {
				state = fmt.Sprintf("也命中, 但 priority %d 较低", rr.Priority)
			}
			others = append(others, fmt.Sprintf("  - %s: %s", rr.Rule, state))
		}
	}
	if len(others) > 0 && d.Conclusion != nil {
		b.WriteString("其他适用的规则:\n" + strings.Join(others, "\n") + "\n")
	}
	if r.Failure != "" {
		fmt.Fprintf(&b, "注意: 和案例的期望不一致: %s\n", r.Failure)
	}
	return b.String()
}

func targetName(t contract.Target) string {
	name := t.API
	if name == "" {
		name = t.Name
	}
	return t.Kind + "/" + name
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
