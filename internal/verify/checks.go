package verify

import (
	"context"
	"regexp"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// The verifier's own checks beyond the verify query and the triggering alert are plugins (package verifycheck): the
// workload health check and the post-merge regression watch. The kernel defines what it asks of them and the shape of
// their answers; when and how an answer changes the outcome stays here (verify.go).

// HealthChecker: the workload health check (design §6.3; verifycheck.Health). A root fix of a Kubernetes workload is
// resolved only while the workload has no other symptom.
type HealthChecker interface {
	Check(ctx context.Context, src port.Source, inc port.Incident, now time.Time) (HealthResult, error)
}

// RegressionWatcher: the post-merge regression watch (design §6.3; verifycheck.Regression): new alerts in the
// namespace since the fix went live.
type RegressionWatcher interface {
	Check(ctx context.Context, src port.Source, inc port.Incident, now time.Time) (RegressionResult, error)
}

// HealthResult: one evaluation.
type HealthResult struct {
	Checked  bool     // the target is a Kubernetes workload and the checks ran
	OK       bool     // no co-located symptom
	Findings []string // short, human-readable (i18n)
}

// RegressionResult: one evaluation.
type RegressionResult struct {
	Checked bool
	Before  int      // alerts firing before the merge
	New     []string // alert identities firing now that did not before (after the exclusions)
	// Concurrent: other changes that went live in the namespace meanwhile: New is then not attributed to this fix.
	Concurrent []string
	// Waiting: new alerts still inside their lag period (verifycheck, verify.regression_lag_aware): no regression yet,
	// but the fix is not resolved while any waits, so waiting never hides one.
	Waiting []string
}

// PodRegex: the pods of a workload named name — Deployment (<name>-<rs hash>-<5>), DaemonSet / ReplicaSet / Job
// (<name>-<5>), StatefulSet (<name>-<ordinal>) — anchored by Prometheus, so "api" does not match "api-gateway-…".
func PodRegex(name string) string {
	n := regexp.QuoteMeta(name)
	return n + `-([a-z0-9]{1,10}-)?[a-z0-9]{5}|` + n + `-[0-9]+`
}

// healthApplies: the workload health check is for root fixes; a mitigation's best outcome is mitigated anyway and
// the root track follows it (design §6.7).
func healthApplies(inc port.Incident) bool {
	return inc.Proposal != nil && !IsMitigation(inc)
}
