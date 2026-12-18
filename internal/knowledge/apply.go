package knowledge

// Apply (architecture v2 A4, design §7.6): the status changes the knowledge_policy gives, as transitions to write into
// the entries' envelopes. Pure: Plan reads a StatsReport, Transition.Apply changes an envelope. The command
// (remedy knowledge apply) writes nothing unless asked and only ever through a status PR, which it never merges.

import (
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Transition: one entry's status change the policy gives.
type Transition struct {
	Ref     string     `json:"ref"`
	ID      string     `json:"id"`
	Version string     `json:"version"`
	Kind    string     `json:"kind"`
	From    string     `json:"from"`
	To      string     `json:"to"`
	Why     string     `json:"why"`   // the statistics behind it and the policy ref (the history line's why)
	Basis   EntryStats `json:"basis"` // the counts it rests on
	// Replacement: to demoted with knowledge_policy.dormant: the entry that stands in (PlanReplacements; "" = not asked).
	Replacement string `json:"replacement,omitempty"`
	Skip        string `json:"skip,omitempty"` // non-empty: not applicable, and why
}

// Plan: the entries whose policy status differs from their status, in the report's order. Entries the set does not
// have (outcomes naming another version or id) are not planned. Kinds other than rule are planned but skipped: only
// rule files carry a writable envelope yet.
func Plan(r StatsReport) []Transition {
	var out []Transition
	for _, es := range r.Entries {
		if !es.InSet || es.RuleStatus == "" || es.RuleStatus == es.Status {
			continue
		}
		t := Transition{Ref: es.Ref, ID: es.ID, Version: es.Version, Kind: es.Kind, From: es.Status, To: es.RuleStatus,
			Why: why(es, r.Policy), Basis: es}
		if es.Kind != KindRule {
			t.Skip = fmt.Sprintf("kind %s: only rule entries are applied", es.Kind)
		}
		out = append(out, t)
	}
	return out
}

// why: the counts that gave the status, and the policy (version and digest).
func why(es EntryStats, p Policy) string {
	var basis string
	switch {
	case es.Status == StatusShadow && es.RuleStatus == StatusActive:
		basis = fmt.Sprintf("%d consecutive correct shadow verdicts (≥ %d; %d right, %d wrong)", es.ShadowStreak,
			p.PromoteConsecutive, es.ShadowCorrect, es.ShadowWrong)
	case es.Status == StatusShadow && es.RuleStatus == StatusDemoted:
		basis = fmt.Sprintf("%d wrong of the last %d shadow verdicts (≥ %d)", es.ShadowLast.Failures, es.ShadowLast.Verifications,
			p.DemoteFailures)
	case es.RuleStatus == StatusDemoted:
		basis = fmt.Sprintf("%d failed of the last %d verifications (≥ %d)", es.Last.Failures, es.Last.Verifications, p.DemoteFailures)
	default:
		basis = fmt.Sprintf("%d failed verifications (≥ %d)", es.Failures, p.ShadowFailures)
	}
	return fmt.Sprintf("%s → %s: %s; %s", es.Status, es.RuleStatus, basis, p.Ref())
}

// Apply writes the transition into env: the new status and a history line (to, at, why, pr). The envelope must be
// the one the transition was planned for: same id, version and status.
func (t Transition) Apply(env *contract.KnowledgeEnvelope, pr string, now time.Time) error {
	switch {
	case env.ID != t.ID:
		return fmt.Errorf("knowledge apply: envelope of %q, transition of %q", env.ID, t.ID)
	case fmt.Sprint(env.Version) != t.Version:
		return fmt.Errorf("knowledge apply: %s is version %d in the file, %s in the statistics", t.ID, env.Version, t.Version)
	case env.Status != t.From:
		return fmt.Errorf("knowledge apply: %s is %s in the file, %s in the statistics", t.ID, env.Status, t.From)
	}
	env.Status = t.To
	env.History = append(env.History, contract.KnowledgeTransition{To: t.To, At: now.UTC(), Why: t.Why, PR: pr, Replacement: t.Replacement})
	return nil
}
