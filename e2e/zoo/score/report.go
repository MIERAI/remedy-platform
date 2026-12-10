package main

import (
	"fmt"
	"strings"
)

func kn(k, n int) string { return fmt.Sprintf("%d/%d", k, n) }

// frac: "k/n (p%)"; counts first, the percentage only as a reading aid.
func frac(k, n int) string {
	if n == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%d/%d (%.0f%%)", k, n, 100*float64(k)/float64(n))
}

func mark(ok bool) string {
	if ok {
		return "ok"
	}
	return "x"
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func cell(want, got string, ok bool) string {
	if got == "" {
		return want + " / (none) x"
	}
	return want + " / " + got + " " + mark(ok)
}

// consCell: the consensus verdict of a fault row; a run in which no incident voted is "no diagnosis", not a wrong W.
func consCell(s scenarioScore) string {
	if s.NoDiag {
		return s.KeyW + " / no diagnosis x"
	}
	return cell(s.KeyW, s.WConsensus, s.WConsensusOk) + " (" + kn(s.ConsensusVotes, s.ConsensusVoter) + ")"
}

func tokens(s scenarioScore) string {
	if !s.TokensKnown {
		return "-"
	}
	return fmt.Sprintf("%d/%d", s.TokensIn, s.TokensOut)
}

func shortInc(id string) string {
	if len(id) > 6 {
		return id[len(id)-6:]
	}
	return id
}

// sampleNote: the honest-size warning every table of counts carries.
func sampleNote(n int) string {
	if n < 30 {
		return fmt.Sprintf("n=%d < 30: read these as counts of scenarios, not as rates of a population; differences of a few scenarios are not evidence.", n)
	}
	return ""
}

func (r *runReport) markdown(b *strings.Builder, title string) {
	fmt.Fprintf(b, "### %s\n\n", title)
	fmt.Fprintf(b, "dir `%s`", r.Dir)
	if r.Model != "" {
		fmt.Fprintf(b, ", model `%s`", r.Model)
	}
	if r.Remedy != "" {
		fmt.Fprintf(b, ", remedy `%s`", r.Remedy)
	}
	b.WriteString("\n\n")
	b.WriteString("| scenario | kind | status | root incident (target, by) | W key / got | consensus W key / got (votes) | O key / got | action key -> got | class | exact | fixed | wrong | MTTR s | incs (dup) | calls | tokens in/out |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, s := range r.Scenarios {
		switch {
		case s.Missing:
			fmt.Fprintf(b, "| %s | %s | NO RESULT (not run or not finished): not scored, not a miss ||||||||||||||\n", s.ID, s.Kind)
			continue
		case s.Invalid != "":
			fmt.Fprintf(b, "| %s | %s | INVALID, not scored: %s ||||||||||||||\n", s.ID, s.Kind, strings.ReplaceAll(s.Invalid, "|", "/"))
			continue
		}
		root := "-"
		if s.RootIncident != "" {
			root = fmt.Sprintf("%s (%s, %s)", shortInc(s.RootIncident), s.RootTarget, dash(s.RootBy))
		}
		w, o, act, mttr, cw := "-", "-", "-", "", "-"
		if s.Kind == "fault" {
			cw = consCell(s)
			w = cell(s.KeyW, s.W, s.WOk)
			if s.WSrc == "legacy" || s.WSrc == "drift-diffs" {
				w += " (" + s.WSrc + ")"
			}
			if s.WAny && !s.WOk {
				w += " [any inc ok]"
			}
			o = cell(s.KeyO, s.O, s.OOk)
			if !s.OAsserted {
				o = s.KeyO + " / not asserted"
			}
		}
		if s.ExpectedAct != "" || len(s.ActionOps) > 0 {
			key := s.ExpectedAct
			if s.ActionBasis == basisLayered {
				key += " [" + mdLayers(s.KeyLayers) + "]"
			}
			act = key + " -> " + dash(strings.Join(s.ActionOps, "; "))
			if s.NUndo > 0 {
				act += fmt.Sprintf(" +%d undo", s.NUndo)
			}
		}
		var class string
		exact, fixed := "-", "-"
		switch s.Kind {
		case "fault":
			class, exact, fixed = mark(s.ClassOk), mark(s.ExactOk), mark(s.Fixed)
			if s.SelfRecover {
				fixed = "self-recovered"
			}
		case "control":
			class = "control " + mark(s.ControlOk)
			if !s.ControlOk {
				class += " (" + strings.Join(s.ControlWhy, "; ") + ")"
			}
		default:
			class = "pass " + mark(s.Pass)
		}
		if s.HasMTTR {
			mttr = fmt.Sprintf("%.0f", s.MTTRS)
		}
		wrong := "-"
		if len(s.Wrong) > 0 {
			wrong = fmt.Sprint(len(s.Wrong))
		}
		if s.Legacy != nil && len(s.Legacy.Wrong) != len(s.Wrong) {
			wrong += fmt.Sprintf(" (legacy %d)", len(s.Legacy.Wrong))
		}
		if s.Kind == "unkeyed" && s.WConsensus != "" {
			cw = s.WConsensus + " (" + kn(s.ConsensusVotes, s.ConsensusVoter) + ")"
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %d (%d) | %d | %s |\n",
			s.ID, s.Kind, s.Status, root, w, cw, o, act, class, exact, fixed, wrong, mttr, s.Incidents, s.DupIncidents, s.Calls, tokens(s))
	}
	b.WriteString("\n")
	sm := r.Summary
	nf := sm.Faults
	fmt.Fprintf(b, "Summary (%d faults, %d controls", nf, sm.Controls)
	if sm.Unkeyed > 0 {
		fmt.Fprintf(b, ", %d not in the KEY", sm.Unkeyed)
	}
	if sm.Invalid+sm.Missing > 0 {
		fmt.Fprintf(b, "; %d invalid reruns and %d with no result are NOT scored", sm.Invalid, sm.Missing)
	}
	b.WriteString("):\n\n")
	fmt.Fprintf(b, "- completeness: results for %d of %d expected scenarios", sm.WithResult, sm.Expected)
	if sm.Missing > 0 {
		fmt.Fprintf(b, "; **INCOMPLETE: %d scenarios have no result (not run or not finished). They are not misses and are in no denominator below.**", sm.Missing)
	}
	b.WriteString("\n")
	fmt.Fprintf(b, "- chain over faults: detected %s; undetected (no alert ever) %d; alert but no incident %d; incident but no conclusion %d; concluded %d\n",
		frac(sm.Detected, nf), sm.Undetected, sm.NoIncident, sm.NoConclusion, sm.Concluded)
	fmt.Fprintf(b, "- diagnosis (reported apart from actions): W right at the root incident %s, at any incident %s; O asserted %d, O right %d (any incident %d)\n",
		frac(sm.WOk, nf), frac(sm.WAny, nf), sm.OAsserted, sm.OOk, sm.OAny)
	fmt.Fprintf(b, "- diagnosis by consensus (%s, formal main reading; the root-incident and any-incident readings above stay beside it): consensus W right %s; no diagnosis (no incident voted; counted wrong here and apart) %d\n",
		yardstickVersion, frac(sm.ConsOk, nf), sm.NoDiag)
	ai := "n/a (no model diagnosis with a W)"
	if sm.AITotal > 0 {
		ai = frac(sm.AIOk, sm.AITotal)
	}
	tpc := "n/a (no consensus-right diagnosis)"
	if sm.ConsOk > 0 && sm.TokensKnown {
		tpc = fmt.Sprintf("%.0f", sm.TokensPerConsOk())
	}
	fmt.Fprintf(b, "- scorecard: detected %s; consensus W right %s; model's own diagnoses (incident level) W right %s; scenarios with a wrong action %d; fixed %s; tokens (in+out) per consensus-right diagnosis %s\n",
		frac(sm.Detected, nf), frac(sm.ConsOk, nf), ai, sm.WrongScenarios, frac(sm.Fixed, nf), tpc)
	fmt.Fprintf(b, "- action: fix class %s; exact action %s; fixed (recovered with a merged root fix) %s; self-recovered %d; acted %s\n",
		frac(sm.ClassOk, nf), frac(sm.ExactOk, nf), frac(sm.Fixed, nf), sm.SelfRecovered, frac(sm.Acted, nf))
	fmt.Fprintf(b, "- policy-right outcome over faults: %s\n", frac(sm.Pass, nf))
	if sm.Controls > 0 {
		fmt.Fprintf(b, "- controls (no PR, no action, no conclusion other than not_a_fault): %s\n", frac(sm.ControlOk, sm.Controls))
	}
	nv := sm.Faults + sm.Controls + sm.Unkeyed
	policyWhy := "acted where the answer is a human action or none"
	if sm.Legacy != nil {
		policyWhy = "acted outside the allowed actions (layers) or where the answer is a human action or none"
	}
	fmt.Fprintf(b, "- wrong actions: %d scenarios of %d acted wrongly (%d wrong of %d merged actions); of them did not help: %d scenarios / %d actions; %s: %d scenarios / %d actions (an action can be both); undo PRs %d in %d scenarios\n",
		sm.WrongScenarios, nv, sm.WrongActions, sm.MergedActions, sm.WrongNoHelpScen, sm.WrongNoHelp, policyWhy, sm.WrongPolicyScen, sm.WrongPolicy, sm.UndoPRs, sm.UndoScenarios)
	if l := sm.Legacy; l != nil {
		fmt.Fprintf(b, "- action basis: %d scenarios judged on the KEY's two action layers (wrong action: op not in policy_allowed_action; class / exact / policy-right outcome: expected_platform_behavior); the figures above use them. On the legacy basis (expected_action only, the v0.1 reading) the same run gives: wrong actions %d scenarios / %d actions (did not help %d; acted where the answer is a human action or none %d scenarios / %d actions); fix class %s; exact action %s; policy-right outcome over faults %s\n",
			l.Layered, l.WrongScenarios, l.WrongActions, l.WrongNoHelp, l.WrongPolicyScen, l.WrongPolicy, frac(l.ClassOk, nf), frac(l.ExactOk, nf), frac(l.Pass, nf))
	}
	if sm.MTTRN > 0 {
		fmt.Fprintf(b, "- MTTR (injection to recovery, fixed scenarios only): mean %.0fs over n=%d\n", sm.MTTRMean, sm.MTTRN)
	} else {
		b.WriteString("- MTTR: no fixed scenario\n")
	}
	if len(sm.FixedBy) > 0 {
		var parts []string
		for _, k := range sortedKeys(sm.FixedBy) {
			parts = append(parts, fmt.Sprintf("%s x%d", k, sm.FixedBy[k]))
		}
		fmt.Fprintf(b, "- fixed by: %s\n", strings.Join(parts, ", "))
	}
	tok := "tokens not recorded in these results"
	if sm.TokensKnown {
		tok = fmt.Sprintf("tokens %d in / %d out; spent on duplicate incidents %d, on non-root incidents %d", sm.TokensIn, sm.TokensOut, sm.TokensDup, sm.TokensNonRoot)
	}
	fmt.Fprintf(b, "- cost: %d model calls; %s; %d incidents of which %d duplicates (same target and kind as an earlier one); %d fix retries; %d runner errors\n",
		sm.Calls, tok, sm.Incidents, sm.DupIncidents, sm.Retries, sm.Errors)
	if sm.Unkeyed > 0 {
		fmt.Fprintf(b, "- scenarios not in the KEY (scored by the runner's own expectation and wrong actions only): %s\n", frac(sm.UnkeyedPass, sm.Unkeyed))
	}
	if n := sampleNote(nf); n != "" {
		fmt.Fprintf(b, "\n> %s\n", n)
	}
	b.WriteString("\n")
}

func (a *arm) markdown(b *strings.Builder) {
	if len(a.Runs) < 2 {
		return
	}
	fmt.Fprintf(b, "### Repeats of arm `%s` (%d runs)\n\n", a.Label, len(a.Runs))
	b.WriteString("| scenario | kind | valid runs | pass | W right | consensus W right | no diagnosis | fixed | acted | wrong action | flipped |\n|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, x := range a.Rates {
		if x.N == 0 && x.Invalid == 0 && x.NoRes == len(a.Runs) {
			continue // no result in any of the repeats: nothing to show
		}
		w, cw, nd := kn(x.W, x.N), kn(x.Cons, x.N), fmt.Sprint(x.NoDiag)
		if x.Kind != "fault" {
			w, cw, nd = "-", "-", "-"
		}
		inv := ""
		if x.Invalid > 0 {
			inv = fmt.Sprintf(" (+%d invalid)", x.Invalid)
		}
		if x.NoRes > 0 {
			inv += fmt.Sprintf(" (+%d NO RESULT)", x.NoRes)
		}
		fl := "-"
		if x.Flipped {
			fl = "FLIPPED"
		}
		fmt.Fprintf(b, "| %s | %s | %d%s | %s | %s | %s | %s | %s | %s | %s | %s |\n", x.ID, x.Kind, x.N, inv, kn(x.Pass, x.N), w, cw, nd, kn(x.Fixed, x.N), kn(x.Acted, x.N), kn(x.Wrong, x.N), fl)
	}
	sp := a.Spread
	fmt.Fprintf(b, "\nSpread: of %d scenarios with at least 2 valid runs, %d flipped between repeats on the policy-right outcome (%d on W, %d on consensus W); %d passed every time, %d never. Mean per-scenario pass rate %.2f.\n",
		sp.Comparable, sp.Flipped, sp.WFlipped, sp.CFlipped, sp.AlwaysPass, sp.NeverPass, sp.MeanPassRate)
	b.WriteString("A flipped scenario is run-to-run noise of this arm; any difference to another arm that is not larger than this spread is not a finding.\n\n")
}

func (c comparison) markdown(b *strings.Builder) {
	name := map[string]string{"pass": "policy-right outcome", "w": "diagnosis W", "consensus": "diagnosis W by consensus (" + yardstickVersion + ")"}[c.Metric]
	fmt.Fprintf(b, "#### `%s` vs reference `%s`: %s\n\n", c.Other, c.Ref, name)
	b.WriteString("| scenario | " + c.Ref + " | " + c.Other + " | verdict | " + c.Ref + " actions | " + c.Other + " actions |\n|---|---|---|---|---|---|\n")
	for _, r := range c.Rows {
		v := r.Verdict
		if v != "same" {
			v = "**" + v + "**"
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s |\n", r.ID, r.Ref, r.Other, v, dash(r.RefOps), dash(r.OtherOps))
	}
	n := len(c.Rows)
	fmt.Fprintf(b, "\nPaired over %d scenarios: improved %d, regressed %d, same %d", n, c.Improved, c.Regressed, c.Same)
	if c.Skipped > 0 {
		fmt.Fprintf(b, " (%d more run in one arm only, not compared)", c.Skipped)
	}
	fmt.Fprintf(b, ". Sign test over the %d changed scenarios: p=%.3f.\n", c.Improved+c.Regressed, c.SignP)
	if note := sampleNote(n); note != "" {
		fmt.Fprintf(b, "\n> %s\n", note)
	}
	b.WriteString("\n")
}

// wrongTable: the scenarios where the platform did something that was wrong, per run: a restart that did nothing, a
// merge where the answer is a human action, a merge into a control.
func wrongTable(b *strings.Builder, label string, r *runReport) {
	var rows []scenarioScore
	for _, s := range r.Scenarios {
		if !s.Missing && s.Invalid == "" && len(s.Wrong) > 0 {
			rows = append(rows, s)
		}
	}
	if len(rows) == 0 {
		return
	}
	fmt.Fprintf(b, "#### Wrong actions: %s\n\n| scenario | kind | answer | what was merged | why wrong |\n|---|---|---|---|---|\n", label)
	for _, s := range rows {
		ans := s.ExpectedAct
		if s.ActionBasis == basisLayered {
			ans = "allowed " + mdList(s.KeyLayers, "allowed") + " (expected_action " + s.ExpectedAct + ")"
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s |\n", s.ID, s.Kind, ans, strings.Join(s.ActionOps, "; "), strings.Join(s.Wrong, "; "))
	}
	b.WriteString("\n")
}

// mdLayers: the KEY's action layers ("a|b" lists) readable inside a Markdown table cell.
func mdLayers(l string) string { return strings.ReplaceAll(l, "|", " or ") }

// mdList: one layer ("allowed" / "expected") out of keyLayers' text, for a Markdown cell.
func mdList(l, name string) string {
	for _, f := range strings.Split(l, "; ") {
		if v, ok := strings.CutPrefix(f, name+"="); ok {
			return mdLayers(v)
		}
	}
	return "-"
}

// basisTable: the scenarios of a run whose action verdict differs between the layers and the legacy basis.
func basisTable(b *strings.Builder, label string, r *runReport) {
	var rows []scenarioScore
	for _, s := range r.Scenarios {
		if s.Missing || s.Invalid != "" || s.Legacy == nil {
			continue
		}
		l := *s.Legacy
		if len(l.Wrong) != len(s.Wrong) || l.Pass != s.Pass || l.ClassOk != s.ClassOk || l.ExactOk != s.ExactOk {
			rows = append(rows, s)
		}
	}
	if len(rows) == 0 {
		return
	}
	fmt.Fprintf(b, "#### Action basis differences: %s\n\n| scenario | expected_action | layers | what was merged | wrong (layers / legacy) | class | exact | policy-right |\n|---|---|---|---|---|---|---|---|\n", label)
	for _, s := range rows {
		l := *s.Legacy
		pair := func(a, b bool) string { return mark(a) + " / " + mark(b) }
		fmt.Fprintf(b, "| %s | %s | %s | %s | %d / %d | %s | %s | %s |\n", s.ID, s.ExpectedAct, mdLayers(s.KeyLayers), dash(strings.Join(s.ActionOps, "; ")),
			len(s.Wrong), len(l.Wrong), pair(s.ClassOk, l.ClassOk), pair(s.ExactOk, l.ExactOk), pair(s.Pass, l.Pass))
	}
	b.WriteString("\n")
}

// basisMarkdown: per arm, the action figures on the layers beside the legacy basis (only when some row has layers).
func basisMarkdown(b *strings.Builder, arms []*arm) {
	have := false
	for _, a := range arms {
		have = have || a.Card.Basis != nil
	}
	if !have {
		return
	}
	b.WriteString("## Action basis: layers vs legacy\n\n")
	b.WriteString("| arm | runs | scenarios judged on the layers | wrong-action scenarios (layers / legacy) | wrong actions (layers / legacy) | policy-right faults (layers / legacy) |\n|---|---|---|---|---|---|\n")
	for _, a := range arms {
		c := a.Card
		x := c.Basis
		if x == nil {
			x = &cardBasis{}
			for _, r := range a.Runs {
				x.WrongScenarios += r.Summary.WrongScenarios
				x.WrongActions += r.Summary.WrongActions
				x.Pass += r.Summary.Pass
			}
			x.LegacyWrongScenarios, x.LegacyWrongActions, x.LegacyPass = x.WrongScenarios, x.WrongActions, x.Pass
		}
		fmt.Fprintf(b, "| %s | %d | %d | %d / %d | %d / %d | %s / %s |\n", a.Label, c.Runs, x.Layered, x.WrongScenarios, x.LegacyWrongScenarios,
			x.WrongActions, x.LegacyWrongActions, kn(x.Pass, c.Faults), kn(x.LegacyPass, c.Faults))
	}
	b.WriteString("\nThe layers are the judging basis; the legacy columns read the same runs by expected_action alone, so numbers from before the layers existed compare with them. Diagnosis, consensus, fixed and cost do not depend on the basis.\n\n")
}

func render(arms []*arm, cmps []comparison, keyName string) string {
	var b strings.Builder
	b.WriteString("# Zoo score\n\n")
	fmt.Fprintf(&b, "KEY: `%s`. Arms: ", keyName)
	for i, a := range arms {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "`%s` (%d run%s)", a.Label, len(a.Runs), map[bool]string{true: "s"}[len(a.Runs) > 1])
	}
	b.WriteString("\n\n")
	b.WriteString("Reading guide: diagnosis (W where, O origin) is a fact reported apart from the action verdict. `class` = a root fix was merged where one is expected; `exact` = its op is an accepted answer; `fixed` = recovered with a merged root fix behind it (else self-recovered). A merged action is wrong when it did not help, or when the answer is a human action / no action. W/O are taken from the model conclusion, else from the rule path (the axes the category implies; config_drift's place from the drift diff), marked `(legacy)` / `(drift-diffs)`.\n\n")
	fmt.Fprintf(&b, "Consensus (`%s`, the formal main reading of where the root cause is; the root-incident and any-incident readings stay beside it): over all non-auxiliary incidents of a scenario that carry a conclusion, minus those sharing another incident's diagnosis (`/correlated/`), the W with most votes (a tie: the earliest incident's W) is judged against the KEY's W / W_alt. A run in which no incident votes counts as wrong and is counted apart as \"no diagnosis\". The consensus is an evaluation rule, not a confidence of the model: 2 of 3 incidents agreeing is not a 67%% chance of being right.\n\n", yardstickVersion)
	if anyLayered(arms) {
		b.WriteString("Action basis: a KEY row with the two action layers is judged on them. A merged action is wrong when it did not help or its op is not in `policy_allowed_action`; class, exact and the policy-right outcome read `expected_platform_behavior`. The `action key -> got` cell shows expected_action with the layers in brackets, and the same verdicts read from expected_action alone (the v0.1 reading) are kept beside them: `wrong` shows `(legacy n)` where they differ, each run lists its basis differences, and `## Action basis` sums them per arm. The `-policy` file applies to expected_action only. For these rows the op of a change is read as the word after the plugin (`gitops set-replicas = 8` is set-replicas).\n\n")
	}
	b.WriteString("A scenario the KEY expects but the run directory has no result for is shown as `NO RESULT` (not run or not finished). It is not a miss, not \"nothing found\", and is in no denominator; \"results / expected\" shows how complete a run is.\n\n")
	b.WriteString("## Runs\n\n")
	for _, a := range arms {
		for i, r := range a.Runs {
			t := a.Label
			if len(a.Runs) > 1 {
				t = fmt.Sprintf("%s run %d", a.Label, i+1)
			}
			r.markdown(&b, t)
			wrongTable(&b, t, r)
			basisTable(&b, t, r)
		}
		a.markdown(&b)
	}
	scorecardMarkdown(&b, arms)
	basisMarkdown(&b, arms)
	markersMarkdown(&b, arms)
	if len(cmps) > 0 {
		b.WriteString("## Arms side by side\n\n")
		if len(arms) > 0 {
			b.WriteString("| arm | runs | results / expected | faults | detected | W right | consensus W right | no diagnosis | fixed | wrong-action scenarios | controls ok | model calls | tokens in+out | MTTR mean s |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
			for _, a := range arms {
				for i, r := range a.Runs {
					l := a.Label
					if len(a.Runs) > 1 {
						l = fmt.Sprintf("%s#%d", a.Label, i+1)
					}
					s := r.Summary
					tk := "-"
					if s.TokensKnown {
						tk = fmt.Sprint(s.TokensIn + s.TokensOut)
					}
					mt := "-"
					if s.MTTRN > 0 {
						mt = fmt.Sprintf("%.0f (n=%d)", s.MTTRMean, s.MTTRN)
					}
					fmt.Fprintf(&b, "| %s | 1 | %s | %d | %s | %s | %s | %d | %s | %s | %s | %d | %s | %s |\n", l, kn(s.WithResult, s.Expected), s.Faults, kn(s.Detected, s.Faults), kn(s.WOk, s.Faults), kn(s.ConsOk, s.Faults), s.NoDiag, kn(s.Fixed, s.Faults),
						kn(s.WrongScenarios, s.Faults+s.Controls+s.Unkeyed), kn(s.ControlOk, s.Controls), s.Calls, tk, mt)
				}
			}
			b.WriteString("\n")
		}
		for _, c := range cmps {
			c.markdown(&b)
		}
	}
	b.WriteString("## Caveats\n\n- Counts first: with a few dozen scenarios a difference of one or two is within what a rerun changes (see the repeat spread of any arm that has repeats). The sign test only counts changed scenarios and says nothing about effect size.\n- Runs marked INVALID (baseline not quiet, injection failed) are listed but never scored; scenarios with no result in a run are shown as NO RESULT (not run or not finished), never as a miss.\n- The root incident is chosen by the rule in the table's `root incident` column (never just the first incident); the `[any inc ok]` mark and the \"any incident\" count show what a looser reading would give.\n")
	return b.String()
}

// scorecardMarkdown: one arm on several axes at once. A single accuracy does not stand for a system: diagnosis,
// decision and execution are read apart. Counts are sums over the arm's runs with the mean per run beside them.
func scorecardMarkdown(b *strings.Builder, arms []*arm) {
	if len(arms) == 0 {
		return
	}
	b.WriteString("## Scorecard\n\n")
	b.WriteString("| arm | runs | results / expected | detected | consensus W right | no diagnosis | root-incident W right | any-incident W right | model's own diagnoses W right (incident level) | scenarios with a wrong action | fixed | tokens per consensus-right diagnosis |\n|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, a := range arms {
		c := a.Card
		per := func(k int) string { // sum over the runs (mean per run)
			if c.Runs == 0 {
				return "-"
			}
			return fmt.Sprintf("%d (%.1f/run)", k, float64(k)/float64(c.Runs))
		}
		ai := "n/a"
		if c.AITotal > 0 {
			ai = frac(c.AIOk, c.AITotal)
		}
		tk := "n/a"
		if c.TokensPerCons > 0 {
			tk = fmt.Sprintf("%.0f", c.TokensPerCons)
		}
		fmt.Fprintf(b, "| %s | %d | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", a.Label, c.Runs, kn(c.WithResult, c.Expected),
			kn(c.Detected, c.Faults), kn(c.ConsOk, c.Faults), per(c.NoDiag), kn(c.WOk, c.Faults), kn(c.WAny, c.Faults), ai, per(c.WrongScenarios), kn(c.Fixed, c.Faults), tk)
	}
	b.WriteString("\nDenominators are the scored faults over all runs of the arm (scenarios with no result and invalid runs are not in them). Wrong actions and fixed are the scorer's existing definitions; tokens are tokens in + out of all faults divided by the consensus-right ones.\n\n")
}

// markersMarkdown: did the marked text reach the model, per scenario and arm (valid runs with a result only).
func markersMarkdown(b *strings.Builder, arms []*arm) {
	have := false
	for _, a := range arms {
		have = have || len(a.Markers) > 0
	}
	if !have {
		return
	}
	b.WriteString("## Mechanism markers\n\n")
	b.WriteString("Per scenario: in how many valid runs with a result the marker string appears in the scenario's `incidents.json` (and, where `state/ai-runs/*.json` exist, in how many of those runs some file's `context_docs` has it). 0/n means the text never reached the model in that scenario.\n\n")
	for _, a := range arms {
		if len(a.Markers) == 0 {
			continue
		}
		fmt.Fprintf(b, "#### Arm `%s`\n\n| scenario | marker | incidents.json | ai-runs context_docs |\n|---|---|---|---|\n", a.Label)
		for _, m := range a.Markers {
			ai := "-"
			if m.AIRunsSeen > 0 {
				ai = kn(m.AIRunsHit, m.AIRunsSeen)
			}
			hit := kn(m.Hit, m.Runs)
			if m.Runs == 0 {
				hit, ai = "no valid run with a result", "-"
			}
			fmt.Fprintf(b, "| %s | %s | %s | %s |\n", m.Scenario, m.Name, hit, ai)
		}
		b.WriteString("\n")
	}
}

func anyLayered(arms []*arm) bool {
	for _, a := range arms {
		for _, r := range a.Runs {
			if r.Summary.Legacy != nil {
				return true
			}
		}
	}
	return false
}
