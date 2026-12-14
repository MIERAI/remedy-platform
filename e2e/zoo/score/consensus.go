package main

import (
	"sort"
	"strings"
	"time"
)

// yardstickVersion names the frozen consensus rule. A change of the rule is a new version, and the history is
// recomputed under it (never silently mixed).
//
// yardstick-v1:
//  1. Subject: every non-auxiliary incident of one scenario in one run (Symptom.source baseline-undo /
//     regression-watch excluded).
//  2. De-duplication: an incident whose diagnosis id contains "/correlated/" shares the lead's diagnosis; excluded.
//  3. An incident without a conclusion (conclusion.category empty) casts no vote.
//  4. An incident's W: the conclusion's where; else the one its category implies (axisrules.AxesOf); config_drift else
//     from the drift diffs (driftWhere). No W: no vote.
//  5. The consensus W is the most voted W; a tie goes to the W of the earliest created incident (CreatedAt, then id).
//  6. No incident votes: the run counts as wrong AND is counted apart as "no diagnosis".
//  7. The consensus is right when it is in the KEY's {W, W_alt}.
//
// The consensus is an evaluation rule, not the model's confidence and not a statistical claim that a majority is right.
const yardstickVersion = "yardstick-v1"

// isSharedDiagnosis: the incident carries a copy of another incident's diagnosis (structured marker in the diagnosis id).
func isSharedDiagnosis(inc incident) bool {
	return inc.Diagnosis != nil && strings.Contains(inc.Diagnosis.ID, "/correlated/")
}

// voteW: the W an incident votes for ("" = no vote: no conclusion, or no W derivable).
func voteW(inc incident) string {
	if !hasConclusion(inc) {
		return ""
	}
	w, _, _, _ := axesOf(inc)
	return w
}

// consensus: the W of a scenario's incidents under yardstick-v1.
type consensus struct {
	W      string // "" = no incident voted
	Votes  int    // votes of W
	Voters int    // incidents that voted
}

func consensusOf(incs []incident) consensus {
	type vote struct {
		at time.Time
		id string
		w  string
	}
	var votes []vote
	for _, inc := range incs {
		if isAux(inc) || isSharedDiagnosis(inc) {
			continue
		}
		if w := voteW(inc); w != "" {
			votes = append(votes, vote{at: inc.CreatedAt, id: inc.ID, w: w})
		}
	}
	if len(votes) == 0 {
		return consensus{}
	}
	sort.SliceStable(votes, func(a, b int) bool {
		if !votes[a].at.Equal(votes[b].at) {
			return votes[a].at.Before(votes[b].at)
		}
		return votes[a].id < votes[b].id
	})
	cnt := map[string]int{}
	best := 0
	for _, v := range votes {
		cnt[v.w]++
		best = max(best, cnt[v.w])
	}
	for _, v := range votes { // earliest first: a tie goes to the earliest incident's W
		if cnt[v.w] == best {
			return consensus{W: v.w, Votes: best, Voters: len(votes)}
		}
	}
	return consensus{}
}

// aiStats: the model's own diagnoses at incident level: non-auxiliary, non-shared incidents diagnosed by the model
// ("ai") that carry a W, and how many of those have a W in want.
func aiStats(incs []incident, want []string) (total, ok int) {
	for _, inc := range incs {
		if isAux(inc) || isSharedDiagnosis(inc) || inc.Diagnosis == nil || inc.Diagnosis.By != "ai" {
			continue
		}
		if w := voteW(inc); w != "" {
			total++
			if contains(want, w) {
				ok++
			}
		}
	}
	return
}
