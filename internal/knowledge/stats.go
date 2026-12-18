package knowledge

// Stats (architecture v2 A4, step 4; design §7.6): hits and verification results per entry version, as a pure function
// of the outcomes (outcome.entry, contract 1.3). Nothing is written to an entry and nothing reads the result while
// diagnosing; the status the two-tier rule would give is shown, never applied.

import (
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// StatsSchema: the schema id of the JSON form.
const StatsSchema = "remedy-knowledge-stats/v1"

// Window: the last Policy.Window verifications of an entry.
type Window struct {
	Verifications int `json:"verifications"`
	Failures      int `json:"failures"`
}

// EntryStats: the counts of one entry version.
type EntryStats struct {
	Ref     string `json:"ref"` // <id>@<version>
	ID      string `json:"id"`
	Version string `json:"version"`
	Kind    string `json:"kind,omitempty"`   // "" = not in the set
	Status  string `json:"status,omitempty"` // the entry's status today; "" = not in the set
	InSet   bool   `json:"in_set"`           // false: outcomes name a version or an id the set does not have
	// Hits: diagnoses that concluded with this entry (outcomes naming it, mitigation track excluded).
	Hits int `json:"hits"`
	// Verifications: hits whose fix went live and was decided by verify (resolved, not-effective, mitigated, regressed).
	Verifications int `json:"verifications"`
	// VerifiedCures: resolved, verified includes cause, and cure is not rollout (CauseRemoved).
	VerifiedCures int `json:"verified_cures"`
	// RolloutOnly: resolved with cure rollout and no cause check — the pods were replaced; not counted as a cure.
	RolloutOnly int `json:"rollout_only"`
	// Failures: verifications that failed (Failed).
	Failures int    `json:"failures"`
	Last     Window `json:"last"`
	// Shadow verdicts (outcome.shadow, contract 1.5): what the entry would have concluded while in shadow, compared with
	// the outcome's verified cause (ShadowVerdict). Undecided: the outcome has no verified cause to compare with.
	ShadowCorrect   int `json:"shadow_correct"`
	ShadowWrong     int `json:"shadow_wrong"`
	ShadowUndecided int `json:"shadow_undecided"`
	// ShadowStreak: consecutive correct verdicts, newest first, since Since; ShadowLast: the last Policy.Window decided
	// verdicts since Since (failures = wrong).
	ShadowStreak int    `json:"shadow_streak"`
	ShadowLast   Window `json:"shadow_last"`
	// Since: when the entry entered its status (its envelope's history); failures, Last and the shadow streak count
	// from then on. nil = no history: everything counts.
	Since *time.Time `json:"since,omitempty"`
	// RuleStatus: the status the policy would give (informational, not applied).
	RuleStatus string     `json:"rule_status"`
	LastAt     *time.Time `json:"last_at,omitempty"`

	streakOpen bool
}

// Unattributed: outcomes without an entry (before contract 1.3, or no entry applies), by who diagnosed and category.
type Unattributed struct {
	By       string `json:"by"`
	Category string `json:"category"`
	// Candidates: for by rule, the rule entries of the set whose family is the category (the rule it may have been).
	Candidates    []string `json:"candidates,omitempty"`
	Outcomes      int      `json:"outcomes"`
	Verifications int      `json:"verifications"`
	VerifiedCures int      `json:"verified_cures"`
	RolloutOnly   int      `json:"rollout_only"`
	Failures      int      `json:"failures"`
}

// Totals over the outcomes read.
type Totals struct {
	Outcomes     int `json:"outcomes"`
	Attributed   int `json:"attributed"`
	Unattributed int `json:"unattributed"`
	Mitigation   int `json:"mitigation_track"` // not counted anywhere: the mitigation's outcome, not the diagnosis's
	// Shared: outcomes of incidents that shared another incident's diagnosis (outcome.shared_from): not counted, the
	// lead's outcome carries the hit.
	Shared int `json:"shared"`
	// Reviews: revert reviews (verify.revert_review, contract 1.8): not counted themselves; a wrong one makes its
	// regressed outcome a hit that is no verification (the regression was not the fix's doing). WrongReverts: those.
	Reviews      int `json:"reviews,omitempty"`
	WrongReverts int `json:"wrong_reverts,omitempty"`
}

// StatsReport: the result of Stats.
type StatsReport struct {
	Schema       string         `json:"schema"`
	At           time.Time      `json:"at"`
	Policy       Policy         `json:"policy"`
	Entries      []EntryStats   `json:"entries"`
	Unattributed []Unattributed `json:"unattributed"`
	Totals       Totals         `json:"totals"`
}

// Verification: verify decided on the outcome's fix (the fix went live).
func Verification(o contract.Outcome) bool {
	switch o.State {
	case contract.OutcomeResolved, contract.OutcomeNotEffective, contract.OutcomeMitigated, contract.OutcomeRegressed:
		return true
	}
	return false
}

// Failed: the verification failed — not effective, only mitigated (symptom gone, cause still there) or regressed.
func Failed(o contract.Outcome) bool {
	switch o.State {
	case contract.OutcomeNotEffective, contract.OutcomeMitigated, contract.OutcomeRegressed:
		return true
	}
	return false
}

// CauseRemoved: the only verification that counts as a cure — resolved, a check of the cause held (verified includes
// cause) and the resolution does not rest on the pods' rollout (cure ≠ rollout). The alert going away does not count.
func CauseRemoved(o contract.Outcome) bool {
	if o.State != contract.OutcomeResolved || o.Cure == contract.CureRollout {
		return false
	}
	for _, v := range o.Verified {
		if v == contract.VerifiedCause {
			return true
		}
	}
	return false
}

func rolloutOnly(o contract.Outcome) bool {
	return o.State == contract.OutcomeResolved && o.Cure == contract.CureRollout && !CauseRemoved(o)
}

// ShadowVerdict: a shadow record against its outcome. decided: the outcome has a verified cause (CauseRemoved, not
// labelled incorrect by a human, not shared, not the mitigation track). correct: the shadow's category is the verified
// cause's (the human's actual category when given) and, when both name one, the same fix op. The model's or any other
// stage's answer is not the reference: only what verify found removed the cause.
func ShadowVerdict(s contract.Shadow, o contract.Outcome) (decided, correct bool) {
	if !CauseRemoved(o) || o.Human == "incorrect" || o.SharedFrom != "" || o.Track == contract.TrackMitigation {
		return false, false
	}
	truth := o.Category
	if o.Actual != "" {
		truth = o.Actual
	}
	if truth == "" || s.Category != truth {
		return true, false
	}
	return true, s.Fix == "" || o.Op == "" || s.Fix == o.Op
}

// StatusFor: the status the policy gives the entry. A shadow entry: DemoteFailures wrong among its last Window
// decided verdicts → demoted; PromoteConsecutive consecutive correct → active; otherwise shadow. Every other entry:
// RuleStatus.
func (p Policy) StatusFor(es EntryStats) string {
	if es.Status == StatusShadow {
		switch {
		case p.DemoteFailures > 0 && es.ShadowLast.Failures >= p.DemoteFailures:
			return StatusDemoted
		case p.PromoteConsecutive > 0 && es.ShadowStreak >= p.PromoteConsecutive:
			return StatusActive
		}
		return StatusShadow
	}
	return p.RuleStatus(es.Status, es.Failures, es.Last.Failures)
}

// RuleStatus: the status the two-tier rule gives an entry with this status, failures and last-window failures.
// Demoted stays demoted; DemoteFailures in the window → demoted; ShadowFailures in all → shadow (an active entry goes
// back, a shadow one stays); otherwise unchanged.
func (p Policy) RuleStatus(status string, failures, windowFailures int) string {
	switch {
	case status == StatusDemoted:
		return StatusDemoted
	case p.DemoteFailures > 0 && windowFailures >= p.DemoteFailures:
		return StatusDemoted
	case p.ShadowFailures > 0 && failures >= p.ShadowFailures:
		return StatusShadow
	case status == "":
		return StatusActive // not in the set: as an active entry would be
	}
	return status
}

// Stats counts the outcomes per entry version. Every entry of the set is listed (zero hits too; look-alike checklists
// never conclude, so they always have zero); versions or ids named by outcomes but missing from the set are listed
// after them. now is only the report's time.
func Stats(set *Set, outcomes []contract.Outcome, p Policy, now time.Time) StatsReport {
	if p.Window <= 0 {
		p.Window = DefaultPolicy.Window
	}
	outs := append([]contract.Outcome(nil), outcomes...)
	sort.SliceStable(outs, func(i, j int) bool { // newest first
		if !outs[i].At.Equal(outs[j].At) {
			return outs[i].At.After(outs[j].At)
		}
		return outs[i].Incident > outs[j].Incident
	})
	r := StatsReport{Schema: StatsSchema, At: now, Policy: p}
	byRef := map[string]*EntryStats{}
	var order []string
	add := func(ref string) *EntryStats {
		if es := byRef[ref]; es != nil {
			return es
		}
		id, ver, _ := strings.Cut(ref, "@")
		byRef[ref] = &EntryStats{Ref: ref, ID: id, Version: ver, streakOpen: true}
		order = append(order, ref)
		return byRef[ref]
	}
	if set != nil {
		for _, e := range set.Entries {
			es := add(e.Ref())
			es.Kind, es.Status, es.InSet = e.Kind, e.Status, true
			if !e.Since.IsZero() {
				since := e.Since
				es.Since = &since
			}
		}
	}
	nSet := len(order)
	unattr := map[[2]string]*Unattributed{}
	wrong := contract.WrongReverts(outs)
	for _, o := range outs {
		r.Totals.Outcomes++
		if contract.IsRevertReview(o.State) {
			r.Totals.Reviews++
			continue
		}
		if o.State == contract.OutcomeRegressed && wrong[o.ReviewKey()] {
			r.Totals.WrongReverts++
			o.State = "" // a hit, not a verification: the review found the revert wrong
		}
		if o.Track == contract.TrackMitigation {
			r.Totals.Mitigation++
			continue
		}
		if o.SharedFrom != "" {
			r.Totals.Shared++
			continue
		}
		for _, sh := range o.Shadow {
			es := add(sh.Entry)
			decided, correct := ShadowVerdict(sh, o)
			switch {
			case !decided:
				es.ShadowUndecided++
				continue
			case correct:
				es.ShadowCorrect++
			default:
				es.ShadowWrong++
			}
			if es.Since != nil && o.At.Before(*es.Since) {
				continue
			}
			if es.streakOpen {
				if correct {
					es.ShadowStreak++
				} else {
					es.streakOpen = false
				}
			}
			if es.ShadowLast.Verifications < p.Window {
				es.ShadowLast.Verifications++
				if !correct {
					es.ShadowLast.Failures++
				}
			}
		}
		if o.Entry == "" {
			r.Totals.Unattributed++
			k := [2]string{o.By, o.Category}
			u := unattr[k]
			if u == nil {
				u = &Unattributed{By: o.By, Category: o.Category}
				unattr[k] = u
			}
			u.Outcomes++
			if Verification(o) {
				u.Verifications++
			}
			if CauseRemoved(o) {
				u.VerifiedCures++
			}
			if rolloutOnly(o) {
				u.RolloutOnly++
			}
			if Failed(o) {
				u.Failures++
			}
			continue
		}
		r.Totals.Attributed++
		es := add(o.Entry)
		es.Hits++
		if es.LastAt == nil {
			at := o.At
			es.LastAt = &at
		}
		if !Verification(o) {
			continue
		}
		es.Verifications++
		failed := Failed(o)
		if CauseRemoved(o) {
			es.VerifiedCures++
		}
		if rolloutOnly(o) {
			es.RolloutOnly++
		}
		if es.Since != nil && o.At.Before(*es.Since) {
			continue // before the entry entered its status
		}
		if failed {
			es.Failures++
		}
		if es.Last.Verifications < p.Window {
			es.Last.Verifications++
			if failed {
				es.Last.Failures++
			}
		}
	}
	extra := order[nSet:]
	sort.Strings(extra)
	for _, ref := range order {
		es := byRef[ref]
		es.RuleStatus = p.StatusFor(*es)
		r.Entries = append(r.Entries, *es)
	}
	for _, u := range unattr {
		if u.By == "rule" && set != nil && u.Category != "" {
			for _, e := range set.Entries {
				if e.Kind == KindRule && e.Family == u.Category {
					u.Candidates = append(u.Candidates, e.Ref())
				}
			}
		}
		r.Unattributed = append(r.Unattributed, *u)
	}
	sort.Slice(r.Unattributed, func(i, j int) bool {
		a, b := r.Unattributed[i], r.Unattributed[j]
		if a.By != b.By {
			return a.By < b.By
		}
		return a.Category < b.Category
	})
	if r.Entries == nil {
		r.Entries = []EntryStats{}
	}
	if r.Unattributed == nil {
		r.Unattributed = []Unattributed{}
	}
	return r
}
