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

// Policy: the two-tier rule (user decision 2026-12-15): an active entry that fails ShadowFailures verifications goes
// back to shadow; DemoteFailures failures among its last Window verifications demote it.
type Policy struct {
	ShadowFailures int `json:"shadow_failures"`
	DemoteFailures int `json:"demote_failures"`
	Window         int `json:"window"`
}

// DefaultPolicy: 1 failure → shadow; 2 of the last 5 → demoted.
var DefaultPolicy = Policy{ShadowFailures: 1, DemoteFailures: 2, Window: 5}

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
	// RuleStatus: the status the two-tier rule would give (informational, not applied).
	RuleStatus string     `json:"rule_status"`
	LastAt     *time.Time `json:"last_at,omitempty"`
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
		byRef[ref] = &EntryStats{Ref: ref, ID: id, Version: ver}
		order = append(order, ref)
		return byRef[ref]
	}
	if set != nil {
		for _, e := range set.Entries {
			es := add(e.Ref())
			es.Kind, es.Status, es.InSet = e.Kind, e.Status, true
		}
	}
	nSet := len(order)
	unattr := map[[2]string]*Unattributed{}
	for _, o := range outs {
		r.Totals.Outcomes++
		if o.Track == contract.TrackMitigation {
			r.Totals.Mitigation++
			continue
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
		if failed {
			es.Failures++
		}
		if CauseRemoved(o) {
			es.VerifiedCures++
		}
		if rolloutOnly(o) {
			es.RolloutOnly++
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
		es.RuleStatus = p.RuleStatus(es.Status, es.Failures, es.Last.Failures)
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
