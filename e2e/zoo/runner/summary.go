package main

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/i18n"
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

func outcomeName(o string) string {
	if t, ok := i18n.Lookup("zoo.outcome." + o); ok {
		return t
	}
	if strings.HasPrefix(o, "false-positive:") {
		return i18n.T("zoo.fp", strings.TrimPrefix(o, "false-positive:"))
	}
	if strings.HasPrefix(o, "no-fix:") {
		return i18n.T("zoo.no-fix", strings.TrimPrefix(o, "no-fix:"))
	}
	if strings.HasPrefix(o, "timeout:") {
		return i18n.T("zoo.timeout", strings.TrimPrefix(o, "timeout:"))
	}
	return o
}

func fixName(f string) string {
	switch f {
	case "":
		return "—"
	case "none":
		return i18n.T("zoo.fix.none")
	case "rollback":
		return i18n.T("zoo.fix.rollback")
	case "manual":
		return i18n.T("zoo.fix.manual")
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

	b.WriteString(i18n.T("zoo.h1", run.Started.Local().Format("2006-01-02")))
	b.WriteString(i18n.T("zoo.model", run.Model, run.Remedy, run.Tag))
	b.WriteString(i18n.T("zoo.run", run.Started.Local().Format("15:04"), run.Finished.Local().Format("15:04")))
	b.WriteString(i18n.T("zoo.truth"))
	b.WriteString(i18n.T("zoo.gate"))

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
	b.WriteString(i18n.T("zoo.score", n, det, n, diag, n, fix, n, out, n, rec, n))

	b.WriteString(i18n.T("zoo.h.each"))
	for _, r := range rs {
		if r.Invalid != "" {
			fmt.Fprintf(&b, "| %s | %s | %s | | | | | | |\n", r.ID, r.Category, i18n.T("zoo.invalid", mdCell(r.Invalid)))
			continue
		}
		d := "—"
		if r.Diagnosed != "" {
			d = fmt.Sprintf("%s %s%s", mark(r.DiagnosisCorrect), r.Diagnosed, i18n.T("rep.paren", r.DiagnosedBy))
		}
		fmt.Fprintf(&b, "| %s | %s | %s %s | %s | %s %s%s | %s | %s %s%s | %s %s | %s |\n",
			r.ID, r.Category, mark(r.Detected), secs(r.DetectSec), d,
			mark(r.FixMatches), fixName(r.FixProposed), i18n.T("rep.paren", fixName(r.ExpectedFix)),
			pr(r), mark(r.OutcomeMatches), outcomeName(r.Outcome), i18n.T("rep.paren", outcomeName(r.ExpectedOutcome)),
			mark(r.Recovered), secs(r.RecoverSec), secs(&r.DurationSec))
	}

	b.WriteString(i18n.T("zoo.h.matrix"))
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

	b.WriteString(i18n.T("zoo.h.gaps"))
	gaps := 0
	for _, r := range rs {
		if r.Invalid != "" || (r.OutcomeMatches && r.DiagnosisCorrect && r.FixMatches) {
			continue
		}
		gaps++
		var why []string
		if !r.Detected {
			why = append(why, i18n.T("zoo.gap.no-alert"))
		} else if !r.Incident {
			why = append(why, i18n.T("zoo.gap.no-incident"))
		}
		if r.Incident && !r.DiagnosisCorrect {
			why = append(why, i18n.T("zoo.gap.diag", orDash(r.Diagnosed), r.Category))
		}
		if !r.FixMatches {
			why = append(why, i18n.T("zoo.gap.fix", fixName(r.FixProposed), fixName(r.ExpectedFix)))
		}
		if !r.OutcomeMatches {
			why = append(why, i18n.T("zoo.gap.outcome", outcomeName(r.Outcome), outcomeName(r.ExpectedOutcome)))
		}
		fmt.Fprintf(&b, "- **%s**: %s\n", r.ID, strings.Join(why, i18n.T("sep.items")))
		for _, ir := range r.Incidents {
			if ir.Reason != "" && ir.ID != "" {
				b.WriteString(i18n.T("zoo.gap.inc", ir.ID, ir.Kind, orDash(ir.Category), mdCell(tail(ir.Reason, 300))))
			}
		}
	}
	if gaps == 0 {
		b.WriteString(i18n.T("zoo.none"))
	}

	if len(controls) > 0 {
		b.WriteString(i18n.T("zoo.h.controls"))
		for _, r := range controls {
			if r.Invalid != "" {
				fmt.Fprintf(&b, "| %s | %s | | | | | |\n", r.ID, i18n.T("zoo.invalid", mdCell(r.Invalid)))
				continue
			}
			fmt.Fprintf(&b, "| %s | %s | %d | %d | %d | %d | %s %s |\n", r.ID, orDash(strings.Join(r.Alerts, ", ")),
				len(r.Incidents), r.FPIncidents, r.FPFixes, r.FPPRs, mark(r.OutcomeMatches), outcomeName(r.Outcome))
		}
	}

	b.WriteString(i18n.T("zoo.h.incidents"))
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
				mit += i18n.T("zoo.mit-report-only")
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s %s %s | %s | %s | %s | %s |\n", r.ID, ir.ID, ir.Kind, ir.Target,
				orDash(ir.Category), ir.Layer, by, orDash(ir.Fix), mit, ir.State, orDash(ir.Label))
		}
	}
	errs := false
	for _, r := range append(append([]Result(nil), rs...), controls...) {
		if len(r.Errors) > 0 {
			if !errs {
				b.WriteString(i18n.T("zoo.h.errors"))
				errs = true
			}
			fmt.Fprintf(&b, "- **%s**\n", r.ID)
			for _, e := range r.Errors {
				fmt.Fprintf(&b, "  - `%s`\n", strings.ReplaceAll(tail(e, 400), "`", "'"))
			}
		}
	}
	b.WriteString(i18n.T("zoo.evidence"))
	return b.String()
}

func pr(r Result) string {
	if !r.PROpened {
		return "—"
	}
	s := "✅ " + secs(r.PRSec)
	if r.Merged != nil && !*r.Merged { // ZOO_NO_MERGE=on
		s += i18n.T("zoo.pr.unmerged")
	}
	if r.GateBypassed { // ZOO_MARK_GATE_BYPASS=on
		s += i18n.T("zoo.pr.gate-bypassed")
	}
	return s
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
