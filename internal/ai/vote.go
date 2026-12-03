package ai

import (
	"context"
	"fmt"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Vote runs independent diagnoses of the same symptom and concludes only when at least Agree of them
// reach the same category. A model that answers differently each time is telling us it does not know:
// disagreement becomes "no conclusion" instead of a coin flip that might send a fix the wrong way.
// It stops early once the outcome is settled (Agree equal answers, or too few runs left to reach it).
type Vote struct {
	D     *Diagnoser
	K     int // runs at most (default 3)
	Agree int // runs that must agree (default K/2+1)
}

func (v *Vote) Diagnose(ctx context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	r, err := v.Run(ctx, s)
	if r == nil {
		return contract.Diagnosis{}, err
	}
	return r.Diagnosis, err
}

// Run returns the run of the winning category (with counters summed over all runs), or the last run
// with its conclusion removed when there is no majority.
func (v *Vote) Run(ctx context.Context, s contract.Symptom) (*Run, error) {
	k, agree := v.K, v.Agree
	if k <= 0 {
		k = 3
	}
	if agree <= 0 {
		agree = k/2 + 1
	}
	var runs []*Run
	count := map[string]int{}
	var votes []string
	var winner string
	for i := 0; i < k; i++ {
		r, err := v.D.Run(ctx, s)
		if err != nil {
			if r != nil {
				r.Votes = append(votes, "error")
			}
			return r, err
		}
		runs = append(runs, r)
		cat := "-"
		if c := r.Diagnosis.Conclusion; c != nil {
			cat = c.Category
			count[cat]++
			if count[cat] >= agree {
				winner = cat
			}
		}
		votes = append(votes, cat)
		if winner != "" {
			break
		}
		best := 0
		for _, n := range count {
			best = max(best, n)
		}
		if best+(k-i-1) < agree {
			break // no category can reach agreement any more
		}
	}
	var out *Run
	for _, r := range runs {
		if winner != "" && r.Diagnosis.Conclusion != nil && r.Diagnosis.Conclusion.Category == winner {
			out = r
			break
		}
	}
	if out == nil {
		out = runs[len(runs)-1]
	}
	merged := *out
	merged.Turns, merged.Queries, merged.ProtocolErrors, merged.Attempts, merged.CostUSD, merged.Duration = 0, 0, 0, 0, 0, 0
	merged.RecheckFailures, merged.Removed = nil, nil
	for _, r := range runs {
		merged.Turns += r.Turns
		merged.Queries += r.Queries
		merged.ProtocolErrors += r.ProtocolErrors
		merged.Attempts += r.Attempts
		merged.CostUSD += r.CostUSD
		merged.Duration += r.Duration
		merged.RecheckFailures = append(merged.RecheckFailures, r.RecheckFailures...)
		merged.Removed = append(merged.Removed, r.Removed...)
	}
	merged.Votes = votes
	tally := fmt.Sprintf("%d 次独立诊断: %s", len(runs), strings.Join(votes, ", "))
	if winner == "" {
		d := merged.Diagnosis
		d.Conclusion, d.Fix, d.Mitigation, d.ReportOnly = nil, nil, nil, true
		d.Reason = joinReason("多次诊断结论不一致, 不下结论("+tally+")", d.Reason)
		merged.Diagnosis = d
	} else {
		merged.Diagnosis.Reason = joinReason(merged.Diagnosis.Reason, fmt.Sprintf("%d/%d 一致(%s)", count[winner], len(runs), tally))
	}
	return &merged, nil
}
