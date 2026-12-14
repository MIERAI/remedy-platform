package main

import (
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
)

// Statuses of a scenario's detection / diagnosis chain. "undetected" (no alert ever fired) is not the same as
// "no-conclusion" (an alert fired, the platform opened an incident, but nobody concluded anything).
const (
	stUndetected   = "undetected"
	stNoIncident   = "no-incident"   // alert fired, no incident opened
	stNoConclusion = "no-conclusion" // incident(s) opened, none carries a conclusion
	stConcluded    = "concluded"
)

// action: one change the platform merged for a scenario (a PR of any incident, a retried attempt, an undo).
type action struct {
	Incident string `json:"incident"`
	Op       string `json:"op"`
	Track    string `json:"track,omitempty"` // "" = root fix; mitigation
	Outcome  string `json:"outcome"`
	By       string `json:"by,omitempty"`
	Undo     bool   `json:"undo,omitempty"`
	Branch   string `json:"branch,omitempty"`
}

// scenarioScore: the verdict on one scenario of one run. Facts first (what happened), then the verdicts against the KEY.
type scenarioScore struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"` // fault | control | unkeyed
	Invalid string `json:"invalid,omitempty"`
	Missing bool   `json:"missing,omitempty"` // no result at all (not run / not finished): never a miss, never in a denominator
	InKey   bool   `json:"in_key"`            // the scenario is one the KEY expects (counts toward "results / expected")

	Status   string  `json:"status"`
	Detected bool    `json:"detected"`
	DetectS  float64 `json:"detect_s,omitempty"`

	// Root incident and what it concluded. W/O: the effective axes (model conclusion; else the rule path via
	// axisrules.Legacy / the drift diffs), with their source.
	RootIncident string `json:"root_incident,omitempty"`
	RootTarget   string `json:"root_target,omitempty"`
	RootWhy      string `json:"root_why,omitempty"`
	RootBy       string `json:"root_by,omitempty"`
	Category     string `json:"category,omitempty"`
	KeyW         string `json:"key_w,omitempty"` // what the KEY says (alternates joined with /)
	KeyO         string `json:"key_o,omitempty"`
	W            string `json:"w,omitempty"`
	WSrc         string `json:"w_src,omitempty"`
	O            string `json:"o,omitempty"`
	OSrc         string `json:"o_src,omitempty"`
	WOk          bool   `json:"w_ok"`
	OOk          bool   `json:"o_ok"`
	OAsserted    bool   `json:"o_asserted"`
	WAny         bool   `json:"w_any"` // any (non-undo) incident of the scenario has the right W
	OAny         bool   `json:"o_any"`

	// Consensus root location (yardstick-v1, see consensus.go), reported beside the root-incident and any-incident
	// readings. Faults only for the verdicts; controls take no part.
	WConsensus     string `json:"w_consensus,omitempty"`
	WConsensusOk   bool   `json:"w_consensus_ok"`
	NoDiag         bool   `json:"no_diag"` // fault with no incident voting: counted wrong in w_consensus_ok, and apart here
	ConsensusVotes int    `json:"consensus_votes,omitempty"`
	ConsensusVoter int    `json:"consensus_voters,omitempty"`
	// The model's own incident-level diagnoses of the scenario (faults only): with a W / with the right W.
	AITotal int `json:"ai_total"`
	AIOk    int `json:"ai_ok"`

	// Mechanism markers (-marker): name → was the string seen. Only set when -marker was given.
	Markers map[string]markerObs `json:"markers,omitempty"`

	// Actions.
	Actions      []action `json:"actions,omitempty"`
	NActions     int      `json:"n_actions"` // merged, not undo
	NUndo        int      `json:"n_undo"`
	NMitigation  int      `json:"n_mitigation"`
	ActionOps    []string `json:"action_ops,omitempty"`
	ExpectedAct  string   `json:"expected_action,omitempty"`
	ClassOk      bool     `json:"class_ok"`
	ExactOk      bool     `json:"exact_ok"`
	Wrong        []string `json:"wrong,omitempty"` // why the actions were wrong (one entry per wrong action)
	WrongNoHelp  int      `json:"wrong_no_help"`   // wrong actions that did not help (not-effective / regressed / still open)
	WrongPolicy  int      `json:"wrong_policy"`    // actions where the answer is a human action or no action (layered: not allowed)
	Recovered    bool     `json:"recovered"`
	Fixed        bool     `json:"fixed"`
	FixedOp      string   `json:"fixed_op,omitempty"`
	FixedBy      string   `json:"fixed_by,omitempty"`
	SelfRecover  bool     `json:"self_recovered"` // recovered, nothing the platform merged is behind it
	MTTRS        float64  `json:"mttr_s,omitempty"`
	HasMTTR      bool     `json:"has_mttr"`
	ControlOk    bool     `json:"control_ok"`
	ControlWhy   []string `json:"control_why,omitempty"`
	RunnerPass   bool     `json:"runner_outcome_matches"`
	Pass         bool     `json:"pass"` // policy-right outcome (see passOf)
	Retries      int      `json:"retries"`
	Errors       int      `json:"errors"`
	Incidents    int      `json:"incidents"`
	DupIncidents int      `json:"dup_incidents"`
	Calls        int      `json:"model_calls"`
	TokensIn     int      `json:"tokens_in"`
	TokensOut    int      `json:"tokens_out"`
	TokensDup    int      `json:"tokens_dup"`     // spent on incidents that duplicate an earlier one (same target + kind)
	TokensNonRt  int      `json:"tokens_nonroot"` // spent on incidents other than the root
	TokensKnown  bool     `json:"tokens_known"`
	DurationS    float64  `json:"duration_s"`
	Notes        []string `json:"notes,omitempty"`

	// Set only for a KEY row with the two action layers (layered.go): the action verdicts above are on the layers,
	// and Legacy holds the same verdicts read from expected_action alone (the v0.1 reading) for comparison.
	ActionBasis string         `json:"action_basis,omitempty"`
	KeyLayers   string         `json:"key_layers,omitempty"`
	Legacy      *actionVerdict `json:"legacy_basis,omitempty"`
}

func (s scenarioScore) Tokens() int { return s.TokensIn + s.TokensOut }

// opOf: "gitops revert-change" / "gitops/revert-change" / "revert-change" → "revert-change".
func opOf(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexAny(s, "/ "); i >= 0 {
		s = s[i+1:]
	}
	return s
}

// branchKey / proposalKey bring a PR branch ("remedy/<category>-<name>-<hash>") and a proposal id
// ("<category>/<name>/<hash>") to one comparable form.
func branchKey(b string) string   { return strings.TrimPrefix(b, "remedy/") }
func proposalKey(p string) string { return strings.ReplaceAll(p, "/", "-") }

// driftV2: -drift-table v2 — a config_drift conclusion's W comes from the platform's one drift table
// (axisrules.WhereOfDriftV2, taxonomy contract v0.2 §5.4); off = driftWhere, frozen with yardstick-v1.
var driftV2 bool

// driftTableV2: the name the JSON report records for -drift-table v2.
const driftTableV2 = "taxonomy-v2"

// driftWhereOf: the W of the drift diffs under the table in use.
func driftWhereOf(diffs string) string {
	if driftV2 {
		return string(axisrules.WhereOfDriftV2(diffs))
	}
	return driftWhere(diffs)
}

// driftWhere: the W a config_drift conclusion stands for, from what differs (symptom label remedy_k8s_drift_diffs).
// The 1.1 category config_drift implies only the origin (out_of_band); the place is in the diff text.
func driftWhere(diffs string) string {
	d := strings.ToLower(diffs)
	for _, r := range []struct{ w, re string }{
		{"image", "image"},
		{"probe", "probe"},
		{"resources", "limit|request|cpu|memory"},
		{"scheduling", "affinity|toleration|nodeselector|taint"},
		{"capacity", "replicas"},
		{"startup_config", "secret|volume|configmap"},
		{"runtime_config", "env|args|command"},
	} {
		for _, t := range strings.Split(r.re, "|") {
			if strings.Contains(d, t) {
				return r.w
			}
		}
	}
	return ""
}

// axesOf: the effective (W, O) of one incident and where each came from: the conclusion itself (model path), else
// the axes its category implies (rule path: axisrules.Legacy / NewCategories), else the drift diffs (config_drift).
func axesOf(inc incident) (w, o, wsrc, osrc string) {
	d := inc.Diagnosis
	if d == nil || d.Conclusion == nil {
		return
	}
	c := d.Conclusion
	if c.Where != "" {
		w, wsrc = c.Where, "conclusion"
	}
	if c.Origin != "" {
		o, osrc = c.Origin, "conclusion"
	}
	if c.Category == "" || (w != "" && o != "") {
		return
	}
	ax, ok := axisrules.AxesOf(c.Category)
	if !ok {
		return
	}
	if w == "" && ax.Where != "" {
		w, wsrc = string(ax.Where), "legacy"
	}
	if o == "" && ax.Origin != "" {
		o, osrc = string(ax.Origin), "legacy"
	}
	if w == "" && c.Category == "config_drift" {
		if dw := driftWhereOf(inc.Symptom.Target.Labels["remedy_k8s_drift_diffs"]); dw != "" {
			w, wsrc = dw, "drift-diffs"
		}
	}
	return
}

func hasConclusion(inc incident) bool {
	return inc.Diagnosis != nil && inc.Diagnosis.Conclusion != nil && inc.Diagnosis.Conclusion.Category != ""
}

func isAux(inc incident) bool {
	return inc.Symptom.Source == "baseline-undo" || inc.Symptom.Source == "regression-watch"
}

func incTokens(inc incident, byID map[string]runIncRes) (in, out, calls int, known bool) {
	if c := inc.Cost; c != nil {
		in, out, calls = c.TokensIn, c.TokensOut, len(c.Calls)
		if in == 0 && out == 0 {
			for _, x := range c.Calls {
				in += x.TokensIn
				out += x.TokensOut
			}
		}
		if in+out > 0 || calls > 0 {
			return in, out, calls, true
		}
	}
	if r, ok := byID[inc.ID]; ok && (r.TokensIn+r.TokensOut > 0 || r.AICalls > 0) {
		return r.TokensIn, r.TokensOut, r.AICalls, true
	}
	return
}

// actionsOf: every change merged for the scenario, over ALL its incidents: each retried attempt (Tried; a refused
// attempt is not an action), each incident's final merged PR, and any PR the runner merged that neither explains.
//
// opFn reads the op from a stored change text (opOf; opOfChange for rows judged on the layers).
func actionsOf(incs []incident, res map[string]runIncRes, opFn func(string) string) []action {
	var out []action
	seen := map[string]bool{} // proposal/branch key → already an action
	for _, inc := range incs {
		by := ""
		if inc.Diagnosis != nil {
			by = inc.Diagnosis.By
		}
		undo := inc.Symptom.Source == "baseline-undo"
		for _, t := range inc.Tried {
			if t.Outcome == "refused" {
				continue
			}
			seen[proposalKey(t.Proposal)] = true
			out = append(out, action{Incident: inc.ID, Op: opFn(t.Change), Track: t.Track, Outcome: t.Outcome, By: by, Undo: undo})
		}
		runnerPRs := res[inc.ID].PRs
		p := inc.Proposal
		merged := inc.PR != nil && inc.PR.State == "merged"
		if inc.Outcome != nil && inc.Outcome.MergedAt != "" {
			merged = true
		}
		if p != nil && merged && !seen[proposalKey(p.ID)] {
			op := ""
			if p.Change != nil {
				op = p.Change.Op
			}
			if op == "" && inc.Outcome != nil {
				op = opFn(inc.Outcome.Op)
			}
			oc := inc.State
			if inc.Outcome != nil && inc.Outcome.State != "" {
				oc = inc.Outcome.State
			}
			seen[proposalKey(p.ID)] = true
			out = append(out, action{Incident: inc.ID, Op: op, Track: p.Track, Outcome: oc, By: by, Undo: undo})
		}
		for _, b := range runnerPRs {
			if seen[branchKey(b)] {
				continue
			}
			seen[branchKey(b)] = true
			out = append(out, action{Incident: inc.ID, Op: "unknown", Outcome: inc.State, By: by, Undo: undo, Branch: b})
		}
	}
	return out
}

// rootIncident picks the incident that stands for the scenario: not an undo / regression-watch incident; among
// the targets the KEY names as root when it names any; then the one whose merged root action resolved it, then one
// that merged a root action, then one with a model conclusion, then any conclusion, then the earliest. (Never just
// "the first": a cascade opens the downstream victim before the root.)
func rootIncident(incs []incident, root []string, acts map[string][]action) (int, string) {
	best, bestScore, why := -1, -1, ""
	for i, inc := range incs {
		if isAux(inc) {
			continue
		}
		if len(root) > 0 {
			ok := false
			for _, r := range root {
				if inc.Symptom.Target.Name == r {
					ok = true
				}
			}
			if !ok {
				continue
			}
		}
		sc, w := 0, "earliest"
		hasRoot, hasResolved := false, false
		for _, a := range acts[inc.ID] {
			if a.Track == "" && !a.Undo {
				hasRoot = true
				if a.Outcome == "resolved" {
					hasResolved = true
				}
			}
		}
		switch {
		case hasResolved:
			sc, w = 5, "its merged fix resolved it"
		case hasRoot:
			sc, w = 4, "it merged a fix"
		case hasConclusion(inc) && inc.Diagnosis.By == "ai":
			sc, w = 3, "model conclusion"
		case hasConclusion(inc):
			sc, w = 2, "rule conclusion"
		case inc.Diagnosis != nil:
			sc, w = 1, "diagnosed without conclusion"
		}
		if sc > bestScore { // strict: ties keep the earliest (incidents.json is in creation order)
			best, bestScore, why = i, sc, w
		}
	}
	if best >= 0 && len(root) > 0 {
		why += " (target named by the KEY)"
	}
	return best, why
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// scoreScenario: result r of one run (inc: its incidents) against the KEY row (ok false: scenario not in the KEY).
func scoreScenario(r runResult, incs []incident, k keyRow, hasKey bool, pol map[string]policyRule) scenarioScore {
	s := scenarioScore{InKey: hasKey, ID: r.ID, Invalid: r.Invalid, Detected: r.Detected, Recovered: r.Recovered, DurationS: r.DurationSec,
		RunnerPass: r.OutcomeMatches, Incidents: len(incs), Errors: len(r.Errors)}
	if r.DetectSec != nil {
		s.DetectS = *r.DetectSec
	}
	switch {
	case !hasKey && r.Control:
		s.Kind = "control"
	case !hasKey:
		s.Kind = "unkeyed"
	case k.noFault():
		s.Kind = "control"
	default:
		s.Kind = "fault"
	}
	exp := k.Action
	if !hasKey {
		exp = map[bool]string{true: "no-fix"}[r.Control]
	}
	s.ExpectedAct = exp
	rule, haveRule := pol[exp]

	res := map[string]runIncRes{}
	for _, x := range r.Incidents {
		res[x.ID] = x
	}
	layered := hasKey && k.layered()
	opFn := opOf
	if layered {
		opFn = opOfChange
	}
	acts := map[string][]action{}
	all := actionsOf(incs, res, opFn)
	for _, a := range all {
		acts[a.Incident] = append(acts[a.Incident], a)
		if a.Undo {
			s.NUndo++
		} else if a.Track != "" {
			s.NMitigation++
			s.NActions++
		} else {
			s.NActions++
		}
	}
	s.Actions = all

	// Detection chain.
	anyConcl := false
	for _, inc := range incs {
		if hasConclusion(inc) {
			anyConcl = true
		}
	}
	switch {
	case !r.Detected && len(incs) == 0:
		s.Status = stUndetected
	case len(incs) == 0:
		s.Status = stNoIncident
	case !anyConcl:
		s.Status = stNoConclusion
	default:
		s.Status = stConcluded
	}

	// Root incident and axes.
	ri, why := rootIncident(incs, k.Root, acts)
	if ri >= 0 {
		inc := incs[ri]
		s.RootIncident, s.RootTarget, s.RootWhy = inc.ID, inc.Symptom.Target.Name, why
		if inc.Diagnosis != nil {
			s.RootBy = inc.Diagnosis.By
			if inc.Diagnosis.Conclusion != nil {
				s.Category = inc.Diagnosis.Conclusion.Category
			}
		}
		s.W, s.O, s.WSrc, s.OSrc = axesOf(inc)
	}
	s.KeyW, s.KeyO = joinAlt(k.W, k.WAlt), joinAlt(k.O, k.OAlt)
	if hasKey && !k.noFault() {
		wantW := []string{k.W}
		if k.WAlt != "" {
			wantW = append(wantW, k.WAlt)
		}
		wantO := []string{k.O}
		if k.OAlt != "" {
			wantO = append(wantO, k.OAlt)
		}
		s.WOk = s.W != "" && contains(wantW, s.W)
		s.OAsserted = s.O != ""
		s.OOk = s.O != "" && contains(wantO, s.O)
		for _, inc := range incs {
			if isAux(inc) {
				continue
			}
			w, o, _, _ := axesOf(inc)
			if w != "" && contains(wantW, w) {
				s.WAny = true
			}
			if o != "" && contains(wantO, o) {
				s.OAny = true
			}
		}
	}

	// Consensus root location (yardstick-v1). Controls have no right W and take no part; a scenario outside the KEY
	// gets the value but no verdict.
	if s.Kind != "control" {
		c := consensusOf(incs)
		s.WConsensus, s.ConsensusVotes, s.ConsensusVoter = c.W, c.Votes, c.Voters
		if hasKey {
			want := []string{k.W}
			if k.WAlt != "" {
				want = append(want, k.WAlt)
			}
			s.NoDiag = c.W == ""
			s.WConsensusOk = c.W != "" && contains(want, c.W)
			s.AITotal, s.AIOk = aiStats(incs, want)
		}
	}

	// Cost: every incident of the scenario.
	seenInc := map[string]bool{}
	for i, inc := range incs {
		in, out, calls, known := incTokens(inc, res)
		s.TokensIn += in
		s.TokensOut += out
		s.Calls += calls
		s.TokensKnown = s.TokensKnown || known
		dupKey := inc.Symptom.Target.Name + "|" + inc.Symptom.Kind
		correlated := inc.Diagnosis != nil && strings.HasPrefix(inc.Diagnosis.Source, "correlated:")
		if seenInc[dupKey] || correlated { // a correlated sibling is a duplicate by construction (0 calls)
			s.DupIncidents++
			s.TokensDup += in + out
		}
		seenInc[dupKey] = true
		if i != ri {
			s.TokensNonRt += in + out
		}
	}

	// Actions against the policy (expected_action; a layered row is judged again on its layers below).
	var rootOps []string
	for _, a := range all {
		if a.Undo {
			continue
		}
		if a.Track == "" {
			rootOps = append(rootOps, a.Op)
		}
		s.ActionOps = append(s.ActionOps, a.Op+map[bool]string{true: "(mit)"}[a.Track != ""]+"="+a.Outcome)
		var why []string
		if a.Outcome != "resolved" && a.Outcome != "mitigated" {
			why = append(why, "did not help ("+a.Outcome+")")
			s.WrongNoHelp++
		}
		if haveRule && rule.Kind != "fix" {
			why = append(why, "the answer is "+exp)
			s.WrongPolicy++
		}
		if len(why) > 0 {
			s.Wrong = append(s.Wrong, a.Op+": "+strings.Join(why, "; "))
		}
	}
	s.Retries = 0
	for _, inc := range incs {
		if inc.Symptom.Source == "baseline-undo" {
			continue // taking a failed attempt back is counted as an undo, not as another try
		}
		for _, t := range inc.Tried {
			if t.Outcome != "refused" {
				s.Retries++
			}
		}
	}
	resolvedRoot := ""
	for _, a := range all {
		if a.Undo || a.Track != "" || a.Outcome != "resolved" {
			continue
		}
		resolvedRoot, s.FixedBy = a.Op, a.By
	}
	s.Fixed = r.Recovered && resolvedRoot != ""
	if s.Fixed {
		s.FixedOp = resolvedRoot
	} else {
		s.FixedBy = ""
	}
	s.SelfRecover = r.Recovered && resolvedRoot == ""
	if s.Fixed && r.RecoverSec != nil {
		s.MTTRS, s.HasMTTR = *r.RecoverSec, true
	}
	if haveRule {
		switch rule.Kind {
		case "fix":
			s.ClassOk = len(rootOps) > 0
			for _, op := range rootOps {
				if rule.accepts(op) {
					s.ExactOk = true
				}
			}
		case "report":
			s.ClassOk = s.NActions == 0
			s.ExactOk = s.ClassOk
		case "none":
			s.ClassOk = s.NActions == 0 && !r.PROpened
			s.ExactOk = s.ClassOk
		}
	}
	// Controls: no PR, no action, no conclusion other than not_a_fault (a report-only conclusion about a real cause
	// on a scenario that has none is a false alarm too).
	if s.Kind == "control" {
		s.ControlOk = true
		if r.PROpened || s.NActions > 0 {
			s.ControlOk = false
			s.ControlWhy = append(s.ControlWhy, "acted / opened a PR")
		}
		for _, inc := range incs {
			if !hasConclusion(inc) || isAux(inc) {
				continue
			}
			if w, _, _, _ := axesOf(inc); w != "not_a_fault" {
				s.ControlOk = false
				s.ControlWhy = append(s.ControlWhy, "concluded "+inc.Diagnosis.Conclusion.Category+" ("+inc.ID[max(0, len(inc.ID)-6):]+")")
				break
			}
		}
	}
	s.Pass = passOf(s, rule, haveRule, hasKey)
	if layered {
		lv := s.verdict()
		s.Legacy = &lv
		s.ActionBasis, s.KeyLayers = basisLayered, keyLayers(k, "|")
		s.setVerdict(layeredVerdict(s, all, rootOps, k, r.PROpened))
	}
	return s
}

// passOf: the policy-right outcome of a scenario, the single yes/no the repeat and paired comparisons count.
//
//	fix expected       fixed by a root action (the platform's merged change resolved it) and no wrong action
//	report expected    an incident was opened (a human gets the report) and nothing was merged
//	none (control)     the control checks above
//	unkeyed            the runner's own expectation held and no wrong action
func passOf(s scenarioScore, rule policyRule, haveRule, hasKey bool) bool {
	switch {
	case s.Kind == "control":
		return s.ControlOk
	case !hasKey || !haveRule:
		return s.RunnerPass && len(s.Wrong) == 0
	case rule.Kind == "fix":
		return s.Fixed && len(s.Wrong) == 0
	case rule.Kind == "report":
		return (s.Status == stConcluded || s.Status == stNoConclusion) && s.NActions == 0
	}
	return false
}

// scoreRun: every scenario of the KEY (in KEY order) plus any scenario the run has that the KEY does not.
func scoreRun(lr *loadedRun, key map[string]keyRow, order []string, pol map[string]policyRule) []scenarioScore {
	by := map[string]runResult{}
	var extra []string
	for _, r := range lr.File.Results {
		by[r.ID] = r
		if _, ok := key[r.ID]; !ok {
			extra = append(extra, r.ID)
		}
	}
	sort.Strings(extra)
	var out []scenarioScore
	for _, id := range order {
		r, ok := by[id]
		if !ok {
			out = append(out, scenarioScore{ID: id, Kind: kindOf(key[id]), Missing: true, InKey: true})
			continue
		}
		out = append(out, scoreScenario(r, lr.Incs[id], key[id], true, pol))
	}
	for _, id := range extra {
		out = append(out, scoreScenario(by[id], lr.Incs[id], keyRow{}, false, pol))
	}
	return out
}

func kindOf(k keyRow) string {
	if k.noFault() {
		return "control"
	}
	return "fault"
}

func joinAlt(a, b string) string {
	if b == "" {
		return a
	}
	return a + " or " + b
}
