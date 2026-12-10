package main

import (
	"math"
	"sort"
)

// summary: the totals of one run. Faults and controls are counted apart (a control has no right W / fix); the
// wrong-action and cost figures cover every valid scenario.
type summary struct {
	Faults, Controls, Unkeyed, Invalid, Missing int

	// Completeness: the scenarios the KEY expects, and how many of them have a result in the run directory. A scenario
	// without a result is not a miss and is in no denominator below.
	Expected, WithResult int

	// Consensus (yardstick-v1), faults only. NoDiag runs are counted wrong in ConsOk's denominator and apart here.
	ConsOk, NoDiag int
	AITotal, AIOk  int // the model's own incident-level diagnoses with a W / with the right W
	FaultTokens    int // tokens (in+out) spent on the faults, the numerator of the cost per consensus-right diagnosis

	// Faults only.
	Detected, Undetected, NoIncident, NoConclusion, Concluded int
	WOk, WAny, OAsserted, OOk, OAny                           int
	ClassOk, ExactOk, Fixed, SelfRecovered, Acted, Pass       int

	// Controls only.
	ControlOk int

	// Every valid scenario.
	WrongScenarios, WrongActions, MergedActions int
	WrongNoHelpScen, WrongNoHelp                int // of the wrong: did not help
	WrongPolicyScen, WrongPolicy                int // of the wrong: acted where the answer is no action
	UndoPRs, UndoScenarios                      int
	MTTRN                                       int
	MTTRMean                                    float64
	Calls, TokensIn, TokensOut                  int
	TokensDup, TokensNonRoot                    int
	TokensKnown                                 bool
	DupIncidents, Incidents, Retries, Errors    int
	FixedBy                                     map[string]int
	UnkeyedPass                                 int

	// Set only when some scenario was judged on the KEY's two action layers: the action figures of the run read
	// from expected_action alone (the v0.1 reading), beside the figures above (layered.go).
	Legacy *basisSummary `json:"Legacy,omitempty"`
}

// basisSummary: the action figures of a run on the legacy basis (every scenario's expected_action verdict).
type basisSummary struct {
	Layered         int `json:"layered"` // scenarios judged on the layers (the rest are the same on both bases)
	WrongScenarios  int `json:"wrong_scenarios"`
	WrongActions    int `json:"wrong_actions"`
	WrongNoHelp     int `json:"wrong_no_help"`
	WrongPolicyScen int `json:"wrong_policy_scenarios"`
	WrongPolicy     int `json:"wrong_policy"`
	ClassOk         int `json:"class_ok"` // faults
	ExactOk         int `json:"exact_ok"` // faults
	Pass            int `json:"pass"`     // faults
}

func summarize(rows []scenarioScore) summary {
	var s summary
	s.FixedBy = map[string]int{}
	var mttr float64
	var lb basisSummary
	for _, r := range rows {
		if r.InKey {
			s.Expected++
			if !r.Missing {
				s.WithResult++
			}
		}
		switch {
		case r.Missing:
			s.Missing++
			continue
		case r.Invalid != "":
			s.Invalid++
			continue
		}
		lv := r.legacyVerdict()
		if r.ActionBasis == basisLayered {
			lb.Layered++
		}
		if r.Kind == "fault" {
			lb.ClassOk += b2i(lv.ClassOk)
			lb.ExactOk += b2i(lv.ExactOk)
			lb.Pass += b2i(lv.Pass)
		}
		lb.WrongScenarios += b2i(len(lv.Wrong) > 0)
		lb.WrongActions += len(lv.Wrong)
		lb.WrongNoHelp += lv.WrongNoHelp
		lb.WrongPolicyScen += b2i(lv.WrongPolicy > 0)
		lb.WrongPolicy += lv.WrongPolicy
		switch r.Kind {
		case "fault":
			s.Faults++
			switch r.Status {
			case stUndetected:
				s.Undetected++
			case stNoIncident:
				s.NoIncident++
				s.Detected++
			case stNoConclusion:
				s.NoConclusion++
				s.Detected++
			default:
				s.Concluded++
				s.Detected++
			}
			s.add(&s.WOk, r.WOk)
			s.add(&s.WAny, r.WAny)
			s.add(&s.OAsserted, r.OAsserted)
			s.add(&s.OOk, r.OOk)
			s.add(&s.OAny, r.OAny)
			s.add(&s.ClassOk, r.ClassOk)
			s.add(&s.ExactOk, r.ExactOk)
			s.add(&s.Fixed, r.Fixed)
			s.add(&s.SelfRecovered, r.SelfRecover)
			s.add(&s.Acted, r.NActions > 0)
			s.add(&s.Pass, r.Pass)
			s.add(&s.ConsOk, r.WConsensusOk)
			s.add(&s.NoDiag, r.NoDiag)
			s.AITotal += r.AITotal
			s.AIOk += r.AIOk
			s.FaultTokens += r.Tokens()
		case "control":
			s.Controls++
			s.add(&s.ControlOk, r.ControlOk)
		default:
			s.Unkeyed++
			s.add(&s.UnkeyedPass, r.Pass)
		}
		if len(r.Wrong) > 0 {
			s.WrongScenarios++
		}
		s.WrongActions += len(r.Wrong)
		s.WrongNoHelp += r.WrongNoHelp
		s.WrongPolicy += r.WrongPolicy
		s.add(&s.WrongNoHelpScen, r.WrongNoHelp > 0)
		s.add(&s.WrongPolicyScen, r.WrongPolicy > 0)
		s.MergedActions += r.NActions
		s.UndoPRs += r.NUndo
		s.add(&s.UndoScenarios, r.NUndo > 0)
		if r.Fixed && r.HasMTTR {
			s.MTTRN++
			mttr += r.MTTRS
			s.FixedBy[r.FixedBy+":"+r.FixedOp]++
		}
		s.Calls += r.Calls
		s.TokensIn += r.TokensIn
		s.TokensOut += r.TokensOut
		s.TokensDup += r.TokensDup
		s.TokensNonRoot += r.TokensNonRt
		s.TokensKnown = s.TokensKnown || r.TokensKnown
		s.DupIncidents += r.DupIncidents
		s.Incidents += r.Incidents
		s.Retries += r.Retries
		s.Errors += r.Errors
	}
	if s.MTTRN > 0 {
		s.MTTRMean = mttr / float64(s.MTTRN)
	}
	if lb.Layered > 0 {
		s.Legacy = &lb
	}
	return s
}

// TokensPerConsOk: tokens (in+out, all faults) per fault whose consensus W is right; 0 when none is.
func (s summary) TokensPerConsOk() float64 {
	if s.ConsOk == 0 {
		return 0
	}
	return float64(s.FaultTokens) / float64(s.ConsOk)
}

func (s *summary) add(p *int, b bool) {
	if b {
		*p++
	}
}

// runReport: one scored result directory.
type runReport struct {
	Dir       string          `json:"dir"`
	Set       string          `json:"set,omitempty"` // the KEY set the run was scored against (LABEL@SET=DIR)
	Model     string          `json:"model,omitempty"`
	Remedy    string          `json:"remedy,omitempty"`
	Scenarios []scenarioScore `json:"scenarios"`
	Summary   summary         `json:"summary"`
}

// arm: runs that are repeats of the same configuration.
type arm struct {
	Label  string       `json:"label"`
	Runs   []*runReport `json:"runs"`
	Rates  []rate       `json:"rates,omitempty"` // per scenario over the valid runs
	Spread spread       `json:"spread"`
	Card   scorecard    `json:"scorecard"`
	// Markers: per scenario and marker, in how many valid runs the marker string was seen (-marker).
	Markers []markerStat `json:"markers,omitempty"`
}

// scorecard: one arm on several axes at once (a single accuracy does not stand for a system). Sums over the arm's
// runs and the mean per run; diagnosis, decision and execution are separate lines.
type scorecard struct {
	Runs           int     `json:"runs"`
	Expected       int     `json:"expected"`    // KEY scenarios x runs
	WithResult     int     `json:"with_result"` // of them, with a result
	Faults         int     `json:"faults"`      // scored faults, all runs
	Detected       int     `json:"detected"`
	ConsOk         int     `json:"consensus_ok"`
	NoDiag         int     `json:"no_diag"`
	WOk            int     `json:"w_ok"`  // root-incident reading
	WAny           int     `json:"w_any"` // any-incident reading
	AITotal        int     `json:"ai_total"`
	AIOk           int     `json:"ai_ok"`
	WrongScenarios int     `json:"wrong_scenarios"` // scenarios with a wrong action (every valid scenario)
	Fixed          int     `json:"fixed"`
	TokensPerCons  float64 `json:"tokens_per_consensus_ok,omitempty"`
	// Set only when some scenario was judged on the KEY's two action layers (see summary.Legacy).
	Basis *cardBasis `json:"action_basis,omitempty"`
}

// cardBasis: the action figures of an arm on the layers and on the legacy basis, summed over its runs.
type cardBasis struct {
	Layered              int `json:"layered"`
	WrongScenarios       int `json:"wrong_scenarios"`
	WrongActions         int `json:"wrong_actions"`
	Pass                 int `json:"pass"`
	LegacyWrongScenarios int `json:"legacy_wrong_scenarios"`
	LegacyWrongActions   int `json:"legacy_wrong_actions"`
	LegacyPass           int `json:"legacy_pass"`
}

func armCard(a *arm) {
	c := scorecard{Runs: len(a.Runs)}
	tok := 0
	var cb cardBasis
	for _, r := range a.Runs {
		s := r.Summary
		if l := s.Legacy; l != nil {
			cb.Layered += l.Layered
			cb.LegacyWrongScenarios += l.WrongScenarios
			cb.LegacyWrongActions += l.WrongActions
			cb.LegacyPass += l.Pass
		} else {
			cb.LegacyWrongScenarios += s.WrongScenarios
			cb.LegacyWrongActions += s.WrongActions
			cb.LegacyPass += s.Pass
		}
		cb.WrongScenarios += s.WrongScenarios
		cb.WrongActions += s.WrongActions
		cb.Pass += s.Pass
		c.Expected += s.Expected
		c.WithResult += s.WithResult
		c.Faults += s.Faults
		c.Detected += s.Detected
		c.ConsOk += s.ConsOk
		c.NoDiag += s.NoDiag
		c.WOk += s.WOk
		c.WAny += s.WAny
		c.AITotal += s.AITotal
		c.AIOk += s.AIOk
		c.WrongScenarios += s.WrongScenarios
		c.Fixed += s.Fixed
		tok += s.FaultTokens
	}
	if c.ConsOk > 0 {
		c.TokensPerCons = float64(tok) / float64(c.ConsOk)
	}
	if cb.Layered > 0 {
		c.Basis = &cb
	}
	a.Card = c
}

// rate: how often a scenario passed over the valid runs of an arm.
type rate struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	N       int    `json:"n"`       // valid runs
	Invalid int    `json:"invalid"` // runs that do not count
	Pass    int    `json:"pass"`
	W       int    `json:"w_ok"`
	Cons    int    `json:"consensus_ok"`
	NoDiag  int    `json:"no_diag"`
	NoRes   int    `json:"no_result"` // runs without any result for the scenario (not run / not finished); in no denominator
	Fixed   int    `json:"fixed"`
	Acted   int    `json:"acted"`
	Wrong   int    `json:"wrong"`
	Flipped bool   `json:"flipped"` // the pass verdict differs between repeats
	WFlip   bool   `json:"w_flipped"`
	CFlip   bool   `json:"consensus_flipped"`
}

// spread: how many scenarios flipped between the repeats of one arm (only scenarios with at least 2 valid runs).
type spread struct {
	Repeats      int `json:"repeats"`
	Comparable   int `json:"comparable"` // scenarios with at least 2 valid runs
	Flipped      int `json:"flipped"`
	WFlipped     int `json:"w_flipped"`
	CFlipped     int `json:"consensus_flipped"`
	AlwaysPass   int `json:"always_pass"`
	NeverPass    int `json:"never_pass"`
	MeanPassRate float64
}

func armRates(a *arm) {
	idx := map[string]*rate{}
	var ids []string
	for _, r := range a.Runs {
		for _, s := range r.Scenarios {
			x := idx[s.ID]
			if x == nil {
				x = &rate{ID: s.ID, Kind: s.Kind}
				idx[s.ID] = x
				ids = append(ids, s.ID)
			}
			switch {
			case s.Missing:
				x.NoRes++
				continue
			case s.Invalid != "":
				x.Invalid++
				continue
			}
			x.N++
			x.Cons += b2i(s.WConsensusOk)
			x.NoDiag += b2i(s.NoDiag)
			x.Pass += b2i(s.Pass)
			x.W += b2i(s.WOk)
			x.Fixed += b2i(s.Fixed)
			x.Acted += b2i(s.NActions > 0)
			x.Wrong += b2i(len(s.Wrong) > 0)
		}
	}
	a.Spread = spread{Repeats: len(a.Runs)}
	var sum float64
	var cnt int
	for _, id := range ids {
		x := idx[id]
		x.Flipped = x.N >= 2 && x.Pass > 0 && x.Pass < x.N
		x.WFlip = x.N >= 2 && x.W > 0 && x.W < x.N
		x.CFlip = x.N >= 2 && x.Cons > 0 && x.Cons < x.N
		a.Rates = append(a.Rates, *x)
		if x.N >= 2 {
			a.Spread.Comparable++
			a.Spread.Flipped += b2i(x.Flipped)
			a.Spread.WFlipped += b2i(x.WFlip)
			a.Spread.CFlipped += b2i(x.CFlip)
			a.Spread.AlwaysPass += b2i(x.Pass == x.N)
			a.Spread.NeverPass += b2i(x.Pass == 0)
		}
		if x.N > 0 {
			sum += float64(x.Pass) / float64(x.N)
			cnt++
		}
	}
	if cnt > 0 {
		a.Spread.MeanPassRate = sum / float64(cnt)
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// pairRow: one scenario of a paired comparison of two arms on one metric.
type pairRow struct {
	ID       string  `json:"id"`
	Ref      string  `json:"ref"`   // "k/n"
	Other    string  `json:"other"` // "k/n"
	RefRate  float64 `json:"ref_rate"`
	OthRate  float64 `json:"other_rate"`
	Verdict  string  `json:"verdict"` // improved | regressed | same
	RefOps   string  `json:"ref_actions,omitempty"`
	OtherOps string  `json:"other_actions,omitempty"`
}

// comparison: reference arm vs another arm, paired by scenario, on the policy-right outcome and on W.
type comparison struct {
	Ref, Other string
	Metric     string // pass | w | consensus
	Rows       []pairRow
	Improved   int
	Regressed  int
	Same       int
	Skipped    int     // scenarios only one of the arms has a valid run of
	SignP      float64 // exact two-sided sign test over the changed scenarios (improved + regressed)
}

// compareArms pairs two arms scenario by scenario. A scenario's rate is k/n over the arm's valid runs; "improved"
// means the other arm's rate is higher. faultsOnly: W is only defined for faults.
func compareArms(ref, oth *arm, metric string) comparison {
	c := comparison{Ref: ref.Label, Other: oth.Label, Metric: metric}
	om := map[string]rate{}
	for _, x := range oth.Rates {
		om[x.ID] = x
	}
	ops := func(a *arm, id string) string {
		last := ""
		for _, r := range a.Runs {
			for _, s := range r.Scenarios {
				if s.ID == id && !s.Missing && s.Invalid == "" {
					last = joinOps(s)
				}
			}
		}
		return last
	}
	for _, x := range ref.Rates {
		y, ok := om[x.ID]
		if !ok || (x.N == 0 && y.N == 0) || (metric != "pass" && x.Kind != "fault") {
			continue // not run in either arm, or W undefined: not part of the comparison
		}
		if x.N == 0 || y.N == 0 {
			c.Skipped++ // run in one arm only
			continue
		}
		get := func(r rate) int {
			switch metric {
			case "w":
				return r.W
			case "consensus":
				return r.Cons
			}
			return r.Pass
		}
		a, b := float64(get(x))/float64(x.N), float64(get(y))/float64(y.N)
		row := pairRow{ID: x.ID, Ref: kn(get(x), x.N), Other: kn(get(y), y.N), RefRate: a, OthRate: b, Verdict: "same",
			RefOps: ops(ref, x.ID), OtherOps: ops(oth, x.ID)}
		switch {
		case b > a:
			row.Verdict = "improved"
			c.Improved++
		case b < a:
			row.Verdict = "regressed"
			c.Regressed++
		default:
			c.Same++
		}
		c.Rows = append(c.Rows, row)
	}
	c.SignP = signTest(c.Improved, c.Regressed)
	return c
}

func joinOps(s scenarioScore) string {
	o := ""
	for i, x := range s.ActionOps {
		if i > 0 {
			o += ", "
		}
		o += x
	}
	return o
}

// signTest: exact two-sided p of the sign test (H0: a changed scenario is equally likely to improve or regress).
func signTest(a, b int) float64 {
	n := a + b
	if n == 0 {
		return 1
	}
	k := min(a, b)
	var p float64
	for i := 0; i <= k; i++ {
		p += binom(n, i)
	}
	p = 2 * p * math.Pow(0.5, float64(n))
	return math.Min(p, 1)
}

func binom(n, k int) float64 {
	r := 1.0
	for i := 1; i <= k; i++ {
		r = r * float64(n-k+i) / float64(i)
	}
	return r
}

func sortedKeys(m map[string]int) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
