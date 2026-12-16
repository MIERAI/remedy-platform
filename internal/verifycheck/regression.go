package verifycheck

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/verify"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// Regression watch (design §6.3「合并后的回退检测」, after STRATUS' transactional no-regression): while a merged fix is
// verified, the namespace must not get worse than it was before the merge. An alert that fires now in the target's
// namespace and was neither pending nor firing at any moment between the symptom's start (−5m) and the merge — held
// for the hold window — makes the outcome
// regressed: the incident is re-diagnosed and the platform proposes a revert of the fix through the normal gates
// (server: regression.go). SLO burn alerts are alerts too, so a rising burn counts.
//
// Excluded: the incident's own triggering alert; Watchdog / InfoInhibitor / severity none; and alerts on the
// incident's own workload when that workload was already unhealthy before the merge (a symptom that was there all
// along and alerts only now is the fault the fix missed — partial, health.go — not a regression the fix caused).

// alertsQuery: the firing alerts of a namespace.
func alertsQuery(ns string) string {
	return fmt.Sprintf(`ALERTS{alertstate="firing",namespace=%q,alertname!~"Watchdog|InfoInhibitor",severity!="none"}`, ns)
}

// beforeQuery: every alert of the namespace that was pending or firing at any moment of the window before the merge
// (from shortly before the symptom started). An alert that fires only after the merge but was already pending before
// it — a consequence of the original fault reaching its `for:` — is not a regression the fix caused.
func beforeQuery(ns string, window time.Duration) string {
	return fmt.Sprintf(`max_over_time(ALERTS{alertstate=~"firing|pending",namespace=%q,alertname!~"Watchdog|InfoInhibitor",severity!="none"}[%ds])`,
		ns, int(window.Seconds()))
}

// k8sSafe: the alphabet of generated name parts (ReplicaSet pod-template hashes, pod suffixes: Kubernetes'
// rand.SafeEncodeString — no vowels, no 0 / 1 / 3), so "node-exporter-x2k4p" is node-exporter, not node.
const k8sSafe = `[bcdfghjklmnpqrstvwxz2456789]`

var podSuffix = []*regexp.Regexp{regexp.MustCompile(`^(.+?)(?:-` + k8sSafe + `{6,10})?-` + k8sSafe + `{5}$`), regexp.MustCompile(`^(.+)-[0-9]+$`)}

// workloadOfPod: the workload a pod name belongs to (Deployment / DaemonSet / Job, StatefulSet); the name itself
// when it does not look generated.
func workloadOfPod(pod string) string {
	for _, re := range podSuffix {
		if m := re.FindStringSubmatch(pod); m != nil {
			return m[1]
		}
	}
	return pod
}

// alertKey: an alert's identity: its name and what it is about (an SLO, a workload, a job), not the pod (replaced
// by a rollout) or the value.
func alertKey(l map[string]string) (key, workload string) {
	workload = l["deployment"]
	for _, k := range []string{"statefulset", "daemonset"} {
		if workload == "" {
			workload = l[k]
		}
	}
	if workload == "" && l["pod"] != "" {
		workload = workloadOfPod(l["pod"])
	}
	about := workload
	for _, k := range []string{"slo", "job_name", "cronjob", "service"} {
		if about == "" {
			about = l[k]
		}
	}
	return l["alertname"] + "/" + about, workload
}

// firing: the alert identities a query of ALERTS returns at t (key → workload).
func firing(ctx context.Context, src vectorSource, q string, t time.Time) (map[string]string, error) {
	ss, err := src.Vector(ctx, q, t)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, s := range ss {
		if s.Value > 0 {
			k, w := alertKey(s.Labels)
			out[k] = w
		}
	}
	return out, nil
}

// Regression: the post-merge regression watch of the verifier (verify.RegressionWatcher). The zero value is the
// watch as it always was.
type Regression struct {
	// LagAware (verify.regression_lag_aware; default off): tell the original fault's lag from a regression
	// (regressionlag.go).
	LagAware bool
	// Lag: the lag period of SLO burn alerts after the fix went live (LagAware; 0 = DefaultRegressionLag).
	Lag time.Duration
}

// Check compares the namespace's alerts now with just before the fix went live.
func (r Regression) Check(ctx context.Context, src port.Source, inc port.Incident, now time.Time) (verify.RegressionResult, error) {
	if r.LagAware {
		lag := r.Lag
		if lag <= 0 {
			lag = DefaultRegressionLag
		}
		return checkRegressionLag(ctx, src, inc, now, lag)
	}
	return checkRegression(ctx, src, inc, now)
}

// checkRegression compares the namespace's alerts now with just before the fix went live.
func checkRegression(ctx context.Context, src port.Source, inc port.Incident, now time.Time) (verify.RegressionResult, error) {
	vs, ok := src.(vectorSource)
	ns := inc.Symptom.Target.Namespace
	if !ok || ns == "" || inc.LiveAt == nil || inc.Proposal == nil || inc.Proposal.Change.Op == "revert" {
		return verify.RegressionResult{}, nil
	}
	before := inc.LiveAt.Add(-time.Minute)
	if inc.PR != nil && inc.PR.MergedAt != nil && inc.PR.MergedAt.Before(*inc.LiveAt) {
		before = inc.PR.MergedAt.Add(-time.Minute)
	}
	window := time.Minute
	if !inc.Symptom.StartsAt.IsZero() && inc.Symptom.StartsAt.Before(before) {
		window = min(before.Sub(inc.Symptom.StartsAt)+5*time.Minute, 2*time.Hour)
	}
	was, err := firing(ctx, vs, beforeQuery(ns, window), before)
	if err != nil {
		return verify.RegressionResult{}, err
	}
	is, err := firing(ctx, vs, alertsQuery(ns), now)
	if err != nil {
		return verify.RegressionResult{}, err
	}
	own := inc.Symptom.Target.Name
	ownWasUnhealthy := false
	for _, w := range was {
		if w == own {
			ownWasUnhealthy = true
		}
	}
	if !ownWasUnhealthy && own != "" { // alerts lag: the workload's restarts tell earlier
		q := HealthQueries(ns, own, "600s", "")["restarts"]
		if res, err := src.Query(ctx, port.Query{Source: src.Name(), Expr: q, At: before, Name: "verify-regression-before"}); err == nil &&
			res.Value != nil && *res.Value >= 1 {
			ownWasUnhealthy = true
		}
	}
	trigger, _ := alertKey(inc.Symptom.Labels)
	r := verify.RegressionResult{Checked: true, Before: len(was)}
	for k, w := range is {
		switch {
		case hasKey(was, k):
		case k == trigger:
		case strings.HasPrefix(k, inc.Symptom.Labels["alertname"]+"/") && w == own:
		case w == own && ownWasUnhealthy:
		default:
			r.New = append(r.New, k)
		}
	}
	sort.Strings(r.New)
	return r, nil
}

func hasKey(m map[string]string, k string) bool { _, ok := m[k]; return ok }

// RevertVerifyQuery: the mitigation verify of a revert: the namespace back to at most as many firing alerts as
// before the reverted fix went live.
func RevertVerifyQuery(ns string) string {
	return "count(" + alertsQuery(ns) + ") or vector(0)"
}
