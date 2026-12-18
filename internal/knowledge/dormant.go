package knowledge

// Dormancy and waking (architecture v2 A4, design §7.6「休眠与唤醒」; knowledge_policy.dormant, default off). A demoted
// entry is dormant: its file stays, nothing evaluates it at run time — and it is not forgotten:
//
//   - a demotion names what stands in for the entry (Replacement): an active or shadow entry of the same family, or
//     "none" — dropping an entry without a stand-in falls back to nothing;
//   - an offline re-test (Retest, `remedy knowledge retest`) replays each dormant rule on the recent cases of the
//     ledger: where the active path failed (the active rules, replayed, do not conclude the verified answer and the
//     outcome was not a correct rule diagnosis) and the dormant rule concludes the verified answer, it would now be
//     right; where it concludes another answer than the verified one, it fires wrongly. Right on at least MinRight
//     such cases with no more wrong fires than the screen allows → wake to shadow (never to active: that takes
//     consecutive correct shadow verdicts and a merged status PR, as for every entry).
//
// Pure functions of the entries, the statistics and the ledger's outcomes and cases; the command writes only through
// status PRs it never merges.

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// DormantPolicy: knowledge_policy.dormant. Recent: the most recent ledger cases (by outcome time) a re-test replays on.
// MinRight: cases where the active path failed and the dormant entry would be right, needed to wake it.
type DormantPolicy struct {
	Recent   int `json:"recent"`
	MinRight int `json:"min_right"`
}

// DefaultDormant: the last 200 cases, one case right.
var DefaultDormant = DormantPolicy{Recent: 200, MinRight: 1}

// Check: both in range.
func (d DormantPolicy) Check() error {
	switch {
	case d.Recent < 1:
		return fmt.Errorf("knowledge_policy: dormant.recent %d (want ≥ 1)", d.Recent)
	case d.MinRight < 1:
		return fmt.Errorf("knowledge_policy: dormant.min_right %d (want ≥ 1)", d.MinRight)
	}
	return nil
}

// Replacement: the entry that stands in for id when it is demoted — of the same family, active or shadow (after the
// plan: not itself being demoted), not a checklist; active before shadow, then more verified cures, more correct
// shadow verdicts, the id. ReplacementNone when there is none.
func Replacement(set *Set, r StatsReport, demoting map[string]bool, id string) string {
	e, ok := set.Get(id)
	if !ok {
		return contract.ReplacementNone
	}
	stats := map[string]EntryStats{}
	for _, es := range r.Entries {
		if es.InSet {
			stats[es.ID] = es
		}
	}
	type cand struct {
		id           string
		active       bool
		cures, right int
	}
	var cs []cand
	for _, o := range set.Entries {
		if o.ID == id || o.Family != e.Family || o.Kind == KindChecklist || demoting[o.ID] ||
			(o.Status != StatusActive && o.Status != StatusShadow) {
			continue
		}
		s := stats[o.ID]
		cs = append(cs, cand{o.ID, o.Status == StatusActive, s.VerifiedCures, s.ShadowCorrect})
	}
	if len(cs) == 0 {
		return contract.ReplacementNone
	}
	sort.Slice(cs, func(i, j int) bool {
		a, b := cs[i], cs[j]
		switch {
		case a.active != b.active:
			return a.active
		case a.cures != b.cures:
			return a.cures > b.cures
		case a.right != b.right:
			return a.right > b.right
		}
		return a.id < b.id
	})
	return cs[0].id
}

// PlanReplacements: every transition to demoted names its replacement (Transition.Replacement, and in Why).
func PlanReplacements(ts []Transition, set *Set, r StatsReport) {
	demoting := map[string]bool{}
	for _, t := range ts {
		if t.To == StatusDemoted {
			demoting[t.ID] = true
		}
	}
	for i := range ts {
		if ts[i].To != StatusDemoted {
			continue
		}
		ts[i].Replacement = Replacement(set, r, demoting, ts[i].ID)
		ts[i].Why += "; replacement: " + ts[i].Replacement
	}
}

// RetestCase: a recent ledger case with a verified answer.
type RetestCase struct {
	ID           string
	Truth        string
	ActiveFailed bool // the active path did not give the verified answer
	Unevaluated  bool // the active rules could not be replayed on it (counted as failed only when the outcome says so)
	c            ScreenCase
}

// RetestResult: one dormant entry's re-test.
type RetestResult struct {
	Ref         string   `json:"ref"`
	ID          string   `json:"id"`
	Version     string   `json:"version"`
	Right       []string `json:"right"`       // cases where the active path failed and the entry gives the verified answer
	WrongFires  []Fire   `json:"wrong_fires"` // cases where it concludes another answer than the verified one
	Cases       int      `json:"cases"`       // cases replayed
	ActiveFail  int      `json:"active_failed"`
	Unevaluated []string `json:"unevaluated,omitempty"`
	Wake        bool     `json:"wake"`
	Why         string   `json:"why"`
}

// RetestCases: the most recent cases (latest outcome per incident, newest first, at most d.Recent) whose outcome gives
// a verified answer (TruthOf), each marked whether the active path failed on it: the outcome is not a rule diagnosis of
// the verified answer and the active rules, replayed on the case, do not conclude it either.
func RetestCases(ctx context.Context, outs []contract.Outcome, cases map[string]*contract.Case, active *rule.Set, d DormantPolicy) []RetestCase {
	latest := map[string]contract.Outcome{}
	for _, o := range outs {
		if o.Track == contract.TrackMitigation || o.SharedFrom != "" {
			continue
		}
		if prev, ok := latest[o.Incident]; !ok || o.At.After(prev.At) {
			latest[o.Incident] = o
		}
	}
	type item struct {
		o contract.Outcome
		c *contract.Case
		t string
	}
	var items []item
	for id, o := range latest {
		c := cases[id]
		truth, ok := TruthOf(o)
		if c == nil || !ok {
			continue
		}
		items = append(items, item{o, c, truth})
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].o.At.Equal(items[j].o.At) {
			return items[i].o.At.After(items[j].o.At)
		}
		return items[i].o.Incident < items[j].o.Incident
	})
	if len(items) > d.Recent {
		items = items[:d.Recent]
	}
	out := make([]RetestCase, 0, len(items))
	for _, it := range items {
		rc := RetestCase{ID: it.o.Incident, Truth: it.t, c: CaseScreen(it.c, CasePast, it.t)}
		ruleRight := it.o.By == "rule" && it.o.Category == it.t && it.o.Human != "incorrect"
		cat, err := conclude(ctx, active, rc.c)
		rc.Unevaluated = err != nil
		rc.ActiveFailed = !ruleRight && (err != nil || cat != it.t)
		out = append(out, rc)
	}
	return out
}

// conclude: the category the rule set concludes on the case ("" = none).
func conclude(ctx context.Context, rs *rule.Set, c ScreenCase) (string, error) {
	if rs == nil || len(rs.Rules) == 0 {
		return "", nil
	}
	at := c.Symptom.StartsAt
	if at.IsZero() {
		at = time.Unix(0, 0).UTC()
	}
	eng := &diagnose.Engine{Rules: rs, Sources: c.Sources, Now: func() time.Time { return at }}
	d, _, err := eng.Trace(ctx, c.Symptom)
	if err != nil {
		return "", err
	}
	if d.Conclusion == nil {
		return "", nil
	}
	return d.Conclusion.Category, nil
}

// Retest replays one dormant rule entry on the cases.
func Retest(ctx context.Context, e Entry, cases []RetestCase, p Policy, d DormantPolicy) RetestResult {
	res := RetestResult{Ref: e.Ref(), ID: e.ID, Version: fmt.Sprint(e.Version), Right: []string{}, WrongFires: []Fire{}}
	r, ok := e.Body.(*rule.Compiled)
	if !ok {
		res.Why = "not a rule: only rule entries are re-tested"
		return res
	}
	set, err := rule.NewSet([]*rule.Compiled{r})
	if err != nil {
		res.Why = err.Error()
		return res
	}
	for _, c := range cases {
		if c.ActiveFailed {
			res.ActiveFail++
		}
		cat, err := conclude(ctx, set, c.c)
		if err != nil {
			res.Unevaluated = append(res.Unevaluated, c.ID)
			continue
		}
		res.Cases++
		switch {
		case cat == "":
		case cat != c.Truth:
			res.WrongFires = append(res.WrongFires, Fire{Case: c.ID, Kind: CasePast, Truth: c.Truth})
		case c.ActiveFailed:
			res.Right = append(res.Right, c.ID)
		}
	}
	res.Wake = len(res.Right) >= d.MinRight && len(res.WrongFires) <= p.MaxFalseFires
	res.Why = fmt.Sprintf("retest on %d recent cases (%d where the active path failed): right on %d %v (need %d), %d wrong fires (allowed %d); %s",
		res.Cases, res.ActiveFail, len(res.Right), res.Right, d.MinRight, len(res.WrongFires), p.MaxFalseFires, p.Ref())
	return res
}

// WakeTransition: the status change a waking re-test gives (demoted → shadow).
func WakeTransition(e Entry, r RetestResult) Transition {
	return Transition{Ref: r.Ref, ID: e.ID, Version: r.Version, Kind: e.Kind, From: StatusDemoted, To: StatusShadow,
		Why: "demoted → shadow: " + r.Why}
}

// Dormant: the dormant (demoted) rule entries and the active rule set of set.
func Dormant(set *Set) (dormant []Entry, active *rule.Set, err error) {
	var act []*rule.Compiled
	for _, e := range set.Entries {
		r, ok := e.Body.(*rule.Compiled)
		if e.Kind != KindRule || !ok {
			continue
		}
		switch e.Status {
		case StatusDemoted:
			dormant = append(dormant, e)
		case StatusActive:
			act = append(act, r)
		}
	}
	active, err = rule.NewSet(act)
	return dormant, active, err
}
