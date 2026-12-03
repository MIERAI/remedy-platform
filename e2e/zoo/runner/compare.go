package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// compare: `runner -compare out.md run-1 run-2 …` — the stability table over several runs of the same catalog:
// per scenario × run the diagnosed category and the outcome, and a class:
//
//	stable-right  every run diagnosed right and ended as expected
//	stable-wrong  every run wrong, with the same diagnosis and outcome each time (a systematic error)
//	flaky         anything else (right sometimes, or wrong in different ways)
func compare(out string, dirs []string) error {
	var runs []Run
	var names []string
	for _, d := range dirs {
		b, err := os.ReadFile(filepath.Join(d, "results.json"))
		if err != nil {
			return err
		}
		var r Run
		if err := json.Unmarshal(b, &r); err != nil {
			return fmt.Errorf("%s: %w", d, err)
		}
		runs = append(runs, r)
		names = append(names, filepath.Base(d))
	}
	var ids []string
	seen := map[string]bool{}
	for _, r := range runs {
		for _, x := range r.Results {
			if !seen[x.ID] {
				seen[x.ID] = true
				ids = append(ids, x.ID)
			}
		}
	}
	find := func(r Run, id string) *Result {
		for i := range r.Results {
			if r.Results[i].ID == id {
				return &r.Results[i]
			}
		}
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# 故障动物园稳定性（%d 次运行）\n\n", len(runs))
	for i, r := range runs {
		fmt.Fprintf(&b, "- %s: %s → %s, remedy `%s`, 模型 `%s`\n", names[i], r.Started.Local().Format("01-02 15:04"), r.Finished.Local().Format("15:04"), r.Remedy, r.Model)
	}
	b.WriteString("\n| 场景 | 期望 |")
	for _, n := range names {
		b.WriteString(" " + n + " |")
	}
	b.WriteString(" 分类 |\n|---|---|")
	for range names {
		b.WriteString("---|")
	}
	b.WriteString("---|\n")
	count := map[string]int{}
	for _, id := range ids {
		var exp string
		var cells []string
		right, total := 0, 0
		sigs := map[string]bool{}
		for _, r := range runs {
			x := find(r, id)
			if x == nil || x.Invalid != "" {
				cells = append(cells, "—")
				continue
			}
			exp = x.Category + " / " + outcomeName(x.ExpectedOutcome)
			if x.Control {
				exp = "无故障 / 没有事件"
			}
			total++
			ok := x.DiagnosisCorrect && x.OutcomeMatches
			if ok {
				right++
			}
			d := orDash(x.Diagnosed)
			if x.Control {
				d = fmt.Sprintf("误报 %d", x.FPIncidents)
			}
			cells = append(cells, fmt.Sprintf("%s %s / %s", mark(ok), d, outcomeName(x.Outcome)))
			sigs[d+"|"+x.Outcome] = true
		}
		class := "flaky"
		switch {
		case total == 0:
			class = "—"
		case right == total:
			class = "stable-right"
		case right == 0 && len(sigs) == 1:
			class = "stable-wrong"
		}
		count[class]++
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", id, exp, strings.Join(cells, " | "), class)
	}
	fmt.Fprintf(&b, "\nstable-right %d · stable-wrong %d · flaky %d\n", count["stable-right"], count["stable-wrong"], count["flaky"])
	return os.WriteFile(out, []byte(b.String()), 0o644)
}
