package knowledge

// The thymus screen (architecture v2 A4, design §7.6): before a candidate entry may run in shadow it is tried against
// "self" — look-alike, control and normal cases and the incidents the platform already diagnosed correctly — and is
// rejected if it concludes on any of them with another answer. It also needs enough verified source cases, from
// distinct instances. The screen only evaluates and records; a candidate reaches the data repository through a PR.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
)

// Kinds of screening cases.
const (
	CasePast   = "past"   // an incident the platform diagnosed correctly (verified cause or a human's "correct")
	CaseCorpus = "corpus" // a look-alike, control or normal case (case/v1 with its expectation)
)

// ScreenCase: one case the candidate is tried on.
type ScreenCase struct {
	ID      string
	Kind    string // past | corpus
	Symptom contract.Symptom
	Sources port.Sources
	// Truth: the correct category; "" = nothing should conclude (a control or normal case).
	Truth string
}

// ScreenInput: a candidate rule and what it is screened with.
type ScreenInput struct {
	Rule     *rule.Compiled
	Envelope contract.KnowledgeEnvelope
	// Outcomes: the ledger's outcomes (the candidate's verified source cases are looked up here).
	Outcomes []contract.Outcome
	// Signatures: the feature signature of each incident that has a case (CaseSignature), by incident id.
	Signatures map[string]string
	Cases      []ScreenCase
	Policy     Policy
}

// Fire: a screening case the candidate concluded on with a different answer.
type Fire struct {
	Case  string `json:"case"`
	Kind  string `json:"kind"`
	Truth string `json:"truth"` // "" = nothing should conclude
}

// ScreenResult: the screen's verdict and its counts.
type ScreenResult struct {
	Entry         string   `json:"entry"`
	Pass          bool     `json:"pass"`
	Reasons       []string `json:"reasons,omitempty"` // why it failed
	VerifiedCases []string `json:"verified_cases"`    // source incidents with a verified cause of the candidate's category
	Signatures    int      `json:"signatures"`        // distinct feature signatures among them
	Cases         int      `json:"cases"`             // screening cases evaluated (own source incidents excluded)
	Unevaluated   []string `json:"unevaluated,omitempty"`
	WrongFires    []Fire   `json:"wrong_fires,omitempty"`
	Corpus        string   `json:"corpus"` // digest of the screening cases (ids, kinds, truths)
	Policy        string   `json:"policy"`
}

// TruthOf: the correct category of a past incident from its outcome — a verified cause (CauseRemoved), else a human's
// label ("correct": the outcome's category; "incorrect" with an actual category: that). ok = false: the outcome says
// nothing reliable (not a past correctly diagnosed incident).
func TruthOf(o contract.Outcome) (string, bool) {
	if o.Track == contract.TrackMitigation || o.SharedFrom != "" {
		return "", false
	}
	switch {
	case o.Human == "incorrect":
		return o.Actual, o.Actual != ""
	case o.Actual != "":
		return o.Actual, true
	case CauseRemoved(o) || o.Human == "correct":
		return o.Category, o.Category != ""
	}
	return "", false
}

// CaseSignature: the feature signature of a case — what tells one instance of a fault from another: the symptom's
// alert and kind, the target (kind, namespace, name or API) and every recorded value (3 significant digits) and text.
// The same incident recorded twice has one signature; two instances of a family differ in at least one of them.
func CaseSignature(c *contract.Case) string {
	if c == nil {
		return ""
	}
	s := c.Symptom
	parts := []string{"kind=" + s.Kind, "alert=" + s.Labels["alertname"], "target=" + s.Target.Kind,
		"ns=" + s.Target.Namespace, "name=" + s.Target.Name, "api=" + s.Target.API}
	keys := make([]string, 0, len(c.Recorded))
	for k := range c.Recorded {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r := c.Recorded[k]
		v := "-"
		if r.Value != nil {
			v = signif(*r.Value)
		}
		parts = append(parts, fmt.Sprintf("%s=%s|%s", k, v, r.Text))
	}
	h := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(h[:8])
}

func signif(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Sprint(v)
	}
	return fmt.Sprintf("%.3g", v)
}

// Screen runs the thymus screen.
func Screen(ctx context.Context, in ScreenInput) ScreenResult {
	p := in.Policy
	r := ScreenResult{Entry: fmt.Sprintf("%s@%d", in.Rule.ID, max(in.Envelope.Version, 1)), Policy: p.Ref(), VerifiedCases: []string{}}
	own := map[string]bool{}
	for _, id := range in.Envelope.Provenance.Incidents {
		own[id] = true
	}
	// 1. verified source cases from distinct instances
	sigs := map[string]bool{}
	seen := map[string]bool{}
	var noCase []string
	for _, o := range in.Outcomes {
		if !own[o.Incident] || seen[o.Incident] || !CauseRemoved(o) || o.SharedFrom != "" || o.Track == contract.TrackMitigation {
			continue
		}
		if truth, ok := TruthOf(o); !ok || truth != in.Rule.Category {
			continue
		}
		seen[o.Incident] = true
		r.VerifiedCases = append(r.VerifiedCases, o.Incident)
		if sig := in.Signatures[o.Incident]; sig != "" {
			sigs[sig] = true
		} else {
			noCase = append(noCase, o.Incident)
		}
	}
	sort.Strings(r.VerifiedCases)
	r.Signatures = len(sigs)
	if len(in.Envelope.Provenance.Incidents) == 0 {
		r.Reasons = append(r.Reasons, "no source incidents (provenance.incidents)")
	}
	if n := len(r.VerifiedCases); n < p.MinVerifiedCases {
		r.Reasons = append(r.Reasons, fmt.Sprintf("%d verified source cases of %s (need %d: resolved, cause check held, not a rollout cure)",
			n, in.Rule.Category, p.MinVerifiedCases))
	}
	if r.Signatures < p.DistinctSignatures {
		why := fmt.Sprintf("%d distinct feature signatures among the verified cases (need %d)", r.Signatures, p.DistinctSignatures)
		if len(noCase) > 0 {
			sort.Strings(noCase)
			why += "; no case recorded for " + strings.Join(noCase, ", ")
		}
		r.Reasons = append(r.Reasons, why)
	}
	// 2. false fires on self
	set, err := rule.NewSet([]*rule.Compiled{in.Rule})
	if err != nil {
		r.Reasons = append(r.Reasons, err.Error())
		return r
	}
	cases := append([]ScreenCase(nil), in.Cases...)
	sort.SliceStable(cases, func(i, j int) bool { return cases[i].ID < cases[j].ID })
	var digest []string
	for _, c := range cases {
		if own[c.ID] {
			continue
		}
		digest = append(digest, c.ID+"|"+c.Kind+"|"+c.Truth)
		at := c.Symptom.StartsAt
		if at.IsZero() {
			at = time.Unix(0, 0).UTC()
		}
		eng := &diagnose.Engine{Rules: set, Sources: c.Sources, Now: func() time.Time { return at }}
		d, _, err := eng.Trace(ctx, c.Symptom)
		if err != nil {
			r.Unevaluated = append(r.Unevaluated, c.ID)
			continue
		}
		r.Cases++
		if d.Conclusion == nil || d.Rule != in.Rule.ID {
			continue
		}
		if c.Truth != in.Rule.Category {
			r.WrongFires = append(r.WrongFires, Fire{Case: c.ID, Kind: c.Kind, Truth: c.Truth})
		}
	}
	h := sha256.Sum256([]byte(strings.Join(digest, "\n")))
	r.Corpus = "sha256:" + hex.EncodeToString(h[:8])
	if r.Cases == 0 {
		r.Reasons = append(r.Reasons, "no screening case could be evaluated (nothing to screen against)")
	}
	if len(r.WrongFires) > p.MaxFalseFires {
		var names []string
		for _, f := range r.WrongFires {
			t := f.Truth
			if t == "" {
				t = "no fault"
			}
			names = append(names, fmt.Sprintf("%s (%s, is %s)", f.Case, f.Kind, t))
		}
		r.Reasons = append(r.Reasons, fmt.Sprintf("%d false fires (allowed %d): %s", len(r.WrongFires), p.MaxFalseFires, strings.Join(names, "; ")))
	}
	r.Pass = len(r.Reasons) == 0
	return r
}

// ApplyScreen writes the result into the envelope: the screening section and a history line. Pass: status shadow (it
// may now run in shadow; it never becomes active here). Fail: status demoted (never evaluated), with the reasons.
func ApplyScreen(env *contract.KnowledgeEnvelope, r ScreenResult, now time.Time) {
	at := now.UTC()
	res := contract.ScreenFail
	if r.Pass {
		res = contract.ScreenPass
	}
	env.Screening = &contract.KnowledgeScreening{Corpus: r.Corpus, WrongFires: len(r.WrongFires), At: &at, Result: res,
		Reasons: r.Reasons, Policy: r.Policy, VerifiedCases: len(r.VerifiedCases), Signatures: r.Signatures, Cases: r.Cases,
		Unevaluated: len(r.Unevaluated)}
	if r.Pass {
		env.Status = StatusShadow
		env.History = append(env.History, contract.KnowledgeTransition{To: StatusShadow, At: at,
			Why: fmt.Sprintf("screen passed: %d verified cases, %d signatures, 0 false fires on %d cases", len(r.VerifiedCases), r.Signatures, r.Cases)})
		return
	}
	env.Status = StatusDemoted
	env.History = append(env.History, contract.KnowledgeTransition{To: StatusDemoted, At: at, Why: "screen failed: " + strings.Join(r.Reasons, "; ")})
}

// CandidateEnvelope: a learned candidate's envelope — version 1, status shadow, provenance learned from the source
// incidents (by cases or model), family = the category.
func CandidateEnvelope(r contract.Rule, by, ref string, incidents []string) contract.KnowledgeEnvelope {
	inc := append([]string(nil), incidents...)
	sort.Strings(inc)
	return contract.KnowledgeEnvelope{Schema: contract.SchemaKnowledge, ID: r.ID, Kind: KindRule, Version: 1, Status: StatusShadow,
		Provenance: contract.KnowledgeProvenance{By: by, Ref: ref, Incidents: inc}, Family: r.Category}
}

// CaseScreen: a recorded case as a screening case; its evidence comes only from the case (casesrc), as in remedy test.
func CaseScreen(c *contract.Case, kind, truth string) ScreenCase {
	s := c.Symptom
	if s.ID == "" {
		s.ID = c.ID
	}
	return ScreenCase{ID: c.ID, Kind: kind, Symptom: s, Sources: casesrc.NewSources(c), Truth: truth}
}

// CorpusTruth: the correct category of a corpus case from its expectation — its category, else the category of the
// rule it expects (categoryOf), else "" (no_match: nothing should conclude). ok = false: the expectation names a rule
// whose category is unknown here.
func CorpusTruth(c *contract.Case, categoryOf func(rule string) string) (string, bool) {
	x := c.Expect
	switch {
	case x.Category != "":
		return x.Category, true
	case x.Rule != "":
		if categoryOf == nil {
			return "", false
		}
		cat := categoryOf(x.Rule)
		return cat, cat != ""
	}
	return "", true
}

// LedgerScreen: the screening cases and source signatures a ledger gives for a candidate rule. A case of an incident
// with an outcome is a past case, with the outcome's truth (TruthOf; skipped without one); the candidate's own shipped
// replay cases (expect.rule = the rule, id "<rule>-<incident>") give its source incidents' signatures; every other
// case is a corpus case with the truth its expectation gives (CorpusTruth; skipped when unknown). A source incident
// without a replay case is signed by its own case.
func LedgerScreen(outs []contract.Outcome, cases map[string]*contract.Case, r *rule.Compiled, incidents []string,
	categoryOf func(string) string) ([]ScreenCase, map[string]string) {
	latest := map[string]contract.Outcome{}
	for _, o := range outs {
		if prev, ok := latest[o.Incident]; !ok || o.At.After(prev.At) {
			latest[o.Incident] = o
		}
	}
	replayOf := map[string]string{} // replay case id → source incident
	for _, id := range incidents {
		replayOf[r.ID+"-"+strings.ToLower(id)] = id
	}
	sigs := map[string]string{}
	var out []ScreenCase
	ids := make([]string, 0, len(cases))
	for id := range cases {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		c := cases[id]
		if src, ok := replayOf[id]; ok && c.Expect.Rule == r.ID {
			sigs[src] = CaseSignature(c)
			continue
		}
		if o, ok := latest[id]; ok {
			if _, has := sigs[id]; !has {
				sigs[id] = CaseSignature(c)
			}
			if truth, ok := TruthOf(o); ok {
				out = append(out, CaseScreen(c, CasePast, truth))
			}
			continue
		}
		if truth, ok := CorpusTruth(c, categoryOf); ok {
			out = append(out, CaseScreen(c, CaseCorpus, truth))
		}
	}
	return out, sigs
}
