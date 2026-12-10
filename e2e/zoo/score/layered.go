package main

import "strings"

// The action verdicts of a scenario on the KEY's two action layers (T2 format, see keyRow):
//
//	wrong action            a merged action is wrong when it did not help, or when its op is not in
//	                        policy_allowed_action (any one of the "|" list is allowed)
//	class / exact / pass    read from expected_platform_behavior (what the platform should do under the current
//	                        design; empty: policy_allowed_action)
//
// A row with the layers is judged on them, and the verdict of the legacy column expected_action is kept beside it
// (scenarioScore.Legacy), so every number of the v0.1 reading stays available for a side-by-side comparison. A row
// without the layers is judged by expected_action alone, exactly as before, and carries no Legacy block.

// actionVerdict: the action-side verdicts of one scenario on one basis.
type actionVerdict struct {
	ClassOk     bool     `json:"class_ok"`
	ExactOk     bool     `json:"exact_ok"`
	Wrong       []string `json:"wrong,omitempty"`
	WrongNoHelp int      `json:"wrong_no_help"`
	WrongPolicy int      `json:"wrong_policy"`
	Pass        bool     `json:"pass"`
}

// basisLayered marks a scenario judged on the two action layers (scenarioScore.ActionBasis).
const basisLayered = "layered"

// layerRule: what a name of the T2 action vocabulary means. report-only / human:... = no automatic action (report),
// no-fix = no action at all, anything else = exactly that op. The legacy names of policy.go (pr, rollback as "revert
// the commit") are not part of this vocabulary and are not translated: in the layers rollback is an image rollback.
func layerRule(name string) policyRule {
	switch {
	case name == "report-only" || strings.HasPrefix(name, "human:"):
		return policyRule{Kind: "report"}
	case name == "no-fix":
		return policyRule{Kind: "none"}
	}
	return policyRule{Kind: "fix", Ops: []string{name}}
}

// opOfChange: the op of a stored change text. The text is "<plugin> <op> [path] [= value] [(file)]"
// (verify.ChangeSummary) or "<plugin>/<op>"; opOf takes its last word, which is the value for
// "gitops set-replicas = 8". Used for rows judged on the layers, where the op must match a name exactly.
func opOfChange(s string) string {
	if strings.HasPrefix(s, " ") { // no plugin: the op is the first word
		if f := strings.Fields(s); len(f) > 0 {
			return f[0]
		}
		return ""
	}
	f := strings.Fields(strings.Replace(strings.TrimSpace(s), "/", " ", 1))
	switch len(f) {
	case 0:
		return ""
	case 1:
		return f[0]
	}
	return f[1]
}

func layersOf(k keyRow) (allowed, expected []string) {
	allowed, expected = k.Allowed, k.Expected
	if len(expected) == 0 {
		expected = allowed
	}
	return
}

func anyKind(names []string, kind string) bool {
	for _, n := range names {
		if layerRule(n).Kind == kind {
			return true
		}
	}
	return false
}

func layerAccepts(names []string, op string) bool {
	for _, n := range names {
		if r := layerRule(n); r.Kind == "fix" && r.accepts(op) {
			return true
		}
	}
	return false
}

// keyLayers: the three action columns of a row, for the report.
func keyLayers(k keyRow, sep string) string {
	allowed, expected := layersOf(k)
	return "preferred=" + dash(k.Preferred) + "; allowed=" + dash(strings.Join(allowed, sep)) + "; expected=" + dash(strings.Join(expected, sep))
}

// layeredVerdict judges the merged actions of s (facts already filled: Kind, Status, NActions, Fixed, ControlOk) on
// the layers of k. rootOps: the ops of the merged root-track actions.
func layeredVerdict(s scenarioScore, all []action, rootOps []string, k keyRow, prOpened bool) actionVerdict {
	allowed, expected := layersOf(k)
	var v actionVerdict
	allowAct := anyKind(allowed, "fix")
	for _, a := range all {
		if a.Undo {
			continue
		}
		var why []string
		if a.Outcome != "resolved" && a.Outcome != "mitigated" {
			why = append(why, "did not help ("+a.Outcome+")")
			v.WrongNoHelp++
		}
		// An op the scorer could not read (a PR only the runner knows of) cannot be matched to a name: it is wrong
		// only where no automatic action is allowed at all.
		if !layerAccepts(allowed, a.Op) && (a.Op != "unknown" || !allowAct) {
			why = append(why, "not an allowed action ("+strings.Join(allowed, "|")+")")
			v.WrongPolicy++
		}
		if len(why) > 0 {
			v.Wrong = append(v.Wrong, a.Op+": "+strings.Join(why, "; "))
		}
	}
	expFix, expReport, expNone := anyKind(expected, "fix"), anyKind(expected, "report"), anyKind(expected, "none")
	if s.NActions == 0 {
		v.ClassOk = expReport || (expNone && !prOpened)
		v.ExactOk = v.ClassOk
	} else {
		v.ClassOk = expFix && len(rootOps) > 0
		for _, op := range rootOps {
			if layerAccepts(expected, op) {
				v.ExactOk = true
			}
		}
	}
	// The policy-right outcome, as passOf but on the layers: a fix expected and fixed with no wrong action, or no
	// action where reporting is expected and an incident was opened.
	switch {
	case s.Kind == "control":
		v.Pass = s.ControlOk
	case s.NActions == 0:
		v.Pass = expReport && (s.Status == stConcluded || s.Status == stNoConclusion)
	default:
		v.Pass = expFix && s.Fixed && len(v.Wrong) == 0
	}
	return v
}

// legacyVerdict: the verdict on expected_action of a scenario (its own block for a layered row, else its fields).
func (s scenarioScore) legacyVerdict() actionVerdict {
	if s.Legacy != nil {
		return *s.Legacy
	}
	return s.verdict()
}

func (s scenarioScore) verdict() actionVerdict {
	return actionVerdict{ClassOk: s.ClassOk, ExactOk: s.ExactOk, Wrong: s.Wrong, WrongNoHelp: s.WrongNoHelp, WrongPolicy: s.WrongPolicy, Pass: s.Pass}
}

func (s *scenarioScore) setVerdict(v actionVerdict) {
	s.ClassOk, s.ExactOk, s.Wrong, s.WrongNoHelp, s.WrongPolicy, s.Pass = v.ClassOk, v.ExactOk, v.Wrong, v.WrongNoHelp, v.WrongPolicy, v.Pass
}
