package verifycheck

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

// The lag-aware regression watch (verify.regression_lag_aware, R3; default off). The plain watch reverted a correct
// fix in about half of the runs of one fault, on alerts that were the original fault's lag, not something the fix
// caused: SLO burn-rate alerts whose windows (5m / 1m and a for:) fire 20–40s after the merge, and a crash-loop
// alert of the fixed workload that was brewing during the fault and turns firing only after the merge. With the
// switch on, three rules change; everything else (the exclusions of regression.go, the hold, the health check) stays:
//
//  1. Pre-existing = pending or firing at any moment from shortly before the symptom started up to the merge itself
//     (not up to one minute before it), and the own workload's restarts are read up to the merge too. Not up to the
//     fix going live: an alert that goes pending during the fix's own rollout may be the fix's doing.
//  2. Own workloads: the incident's target and the workload a revert-change was redirected to
//     (action_policy.revert_upstream; the one the health check checks as well, health.go upstreamOf); an alert's
//     workload is also read from a `workload` label. The own-workload exclusions apply to non-SLO alerts only: the
//     health check does not look at SLO alerts, so excluding one here would hide it for good.
//  3. A new SLO alert (label `slo`) is not a regression while the fix has been live for less than the lag period: it
//     waits (RegressionResult.Waiting: the fix is not resolved meanwhile, so waiting never hides it). Still firing
//     after the lag period, it is new like any other alert (and then held for the hold window).

// DefaultRegressionLag: the lag period of SLO burn alerts after a fix went live (a 5m burn window and a for: of 1m,
// with room for the scrape and rule intervals).
const DefaultRegressionLag = 6 * time.Minute

// alertOf: an alert's identity (alertKey: unchanged) and what the lag-aware watch reads besides.
type alertOf struct {
	workload string // alertKey's workload, else the `workload` label
	slo      bool
}

func lagAlert(l map[string]string) (string, alertOf) {
	k, w := alertKey(l)
	if w == "" {
		w = l["workload"]
	}
	return k, alertOf{workload: w, slo: l["slo"] != ""}
}

func firingLag(ctx context.Context, src vectorSource, q string, t time.Time) (map[string]alertOf, error) {
	ss, err := src.Vector(ctx, q, t)
	if err != nil {
		return nil, err
	}
	out := map[string]alertOf{}
	for _, s := range ss {
		if s.Value > 0 {
			k, a := lagAlert(s.Labels)
			out[k] = a
		}
	}
	return out, nil
}

// beforeWindow: the before-set's range, ending at merge: from 5 minutes before the symptom started (at most 2h),
// else the 2 minutes before the merge.
func beforeWindow(start, merge time.Time) time.Duration {
	if !start.IsZero() && start.Before(merge.Add(-time.Minute)) {
		return min(merge.Sub(start)+5*time.Minute, 2*time.Hour)
	}
	return 2 * time.Minute
}

func checkRegressionLag(ctx context.Context, src port.Source, inc port.Incident, now time.Time, lag time.Duration) (verify.RegressionResult, error) {
	vs, ok := src.(vectorSource)
	ns := inc.Symptom.Target.Namespace
	if !ok || ns == "" || inc.LiveAt == nil || inc.Proposal == nil || inc.Proposal.Change.Op == "revert" {
		return verify.RegressionResult{}, nil
	}
	merge := *inc.LiveAt
	if inc.PR != nil && inc.PR.MergedAt != nil && inc.PR.MergedAt.Before(merge) {
		merge = *inc.PR.MergedAt
	}
	was, err := firingLag(ctx, vs, beforeQuery(ns, beforeWindow(inc.Symptom.StartsAt, merge)), merge)
	if err != nil {
		return verify.RegressionResult{}, err
	}
	is, err := firingLag(ctx, vs, alertsQuery(ns), now)
	if err != nil {
		return verify.RegressionResult{}, err
	}
	// own workloads → unhealthy before the merge
	own := map[string]bool{}
	for _, w := range []string{inc.Symptom.Target.Name, upstreamName(inc)} {
		if w != "" {
			own[w] = false
		}
	}
	for _, a := range was {
		if _, ok := own[a.workload]; ok && !a.slo {
			own[a.workload] = true
		}
	}
	for w, bad := range own {
		if bad {
			continue
		}
		q := HealthQueries(ns, w, "600s", "")["restarts"]
		if res, err := src.Query(ctx, port.Query{Source: src.Name(), Expr: q, At: merge, Name: "verify-regression-before"}); err == nil &&
			res.Value != nil && *res.Value >= 1 {
			own[w] = true
		}
	}
	trigger, _ := alertKey(inc.Symptom.Labels)
	r := verify.RegressionResult{Checked: true, Before: len(was)}
	for k, a := range is {
		_, mine := own[a.workload]
		switch {
		case hasLag(was, k):
		case k == trigger:
		case !a.slo && mine && strings.HasPrefix(k, inc.Symptom.Labels["alertname"]+"/"):
		case !a.slo && own[a.workload]:
		case a.slo && now.Before(inc.LiveAt.Add(lag)):
			r.Waiting = append(r.Waiting, k)
		default:
			r.New = append(r.New, k)
		}
	}
	sort.Strings(r.New)
	sort.Strings(r.Waiting)
	return r, nil
}

func hasLag(m map[string]alertOf, k string) bool { _, ok := m[k]; return ok }

func upstreamName(inc port.Incident) string {
	n, _ := upstreamOf(inc)
	return n
}
