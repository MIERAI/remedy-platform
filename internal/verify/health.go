package verify

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// Workload health (design §6.3「同一 workload 的其他症状」): a fix can clear the alert it was aimed at while the
// workload stays broken — a CPU limit raised for CPUThrottlingHigh while the same container crash-loops on a 4Mi
// memory limit (zoo, 12-03: the CPU fix was recorded resolved, the memory fault remained). So a root fix of a
// Kubernetes workload is resolved only when, besides its verify query and the triggering alert, the workload is
// healthy: no container restarts since the fix went live, no container waiting in a failure state, no other alert
// firing for its pods or for the workload itself. Generic Kubernetes semantics (kube-state-metrics, ALERTS); no
// data = healthy (an absent exporter is not a symptom).

// DefaultHealthWindow: the restart window (capped at the time since the fix went live).
const DefaultHealthWindow = 5 * time.Minute

// failingWaitReasons: container waiting reasons that mean the container cannot run.
const failingWaitReasons = "CrashLoopBackOff|CreateContainerConfigError|CreateContainerError|ImagePullBackOff|ErrImagePull|InvalidImageName|RunContainerError"

// Health: the workload health check of the verifier.
type Health struct {
	Window time.Duration // restart window (default DefaultHealthWindow)
}

// HealthResult: one evaluation.
type HealthResult struct {
	Checked  bool     // the target is a Kubernetes workload and the checks ran
	OK       bool     // no co-located symptom
	Findings []string // short, human-readable (i18n)
}

// PodRegex: the pods of a workload named name — Deployment (<name>-<rs hash>-<5>), DaemonSet / ReplicaSet / Job
// (<name>-<5>), StatefulSet (<name>-<ordinal>) — anchored by Prometheus, so "api" does not match "api-gateway-…".
func PodRegex(name string) string {
	n := regexp.QuoteMeta(name)
	return n + `-([a-z0-9]{1,10}-)?[a-z0-9]{5}|` + n + `-[0-9]+`
}

// HealthQueries: the checks for a target (exported for docs and tests). window is a PromQL duration.
func HealthQueries(ns, name, window, triggerAlert string) map[string]string {
	sel := fmt.Sprintf(`namespace=%q,pod=~%q`, ns, PodRegex(name))
	other := fmt.Sprintf(`alertstate="firing",namespace=%q,alertname!~"Watchdog|InfoInhibitor",severity!="none"`, ns)
	if triggerAlert != "" {
		other += fmt.Sprintf(`,alertname!=%q`, triggerAlert)
	}
	return map[string]string{
		"restarts": fmt.Sprintf(`sum(increase(kube_pod_container_status_restarts_total{%s}[%s]))`, sel, window),
		"waiting":  fmt.Sprintf(`sum by (reason) (kube_pod_container_status_waiting_reason{%s,reason=~%q})`, sel, failingWaitReasons),
		"oom":      fmt.Sprintf(`sum(kube_pod_container_status_last_terminated_reason{%s,reason="OOMKilled"})`, sel),
		"alerts": fmt.Sprintf(`count by (alertname) (ALERTS{%s,pod=~%q} or ALERTS{%s,deployment=%q} or ALERTS{%s,statefulset=%q} or ALERTS{%s,daemonset=%q})`,
			other, PodRegex(name), other, name, other, name, other, name),
	}
}

// vectorSource: a source that returns every series (prometheus.Source).
type vectorSource interface {
	Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error)
}

// Check evaluates the health of inc's target at now. Targets that are not Kubernetes workloads are not checked.
func (h *Health) Check(ctx context.Context, src port.Source, inc port.Incident, now time.Time) (HealthResult, error) {
	t := inc.Symptom.Target
	if t.Namespace == "" || t.Name == "" || (t.Kind != "k8s-workload" && t.Kind != "factory-api") {
		return HealthResult{OK: true}, nil
	}
	window := h.Window
	if window <= 0 {
		window = DefaultHealthWindow
	}
	if inc.LiveAt != nil { // restarts before the fix went live are the symptom it fixed, not a new one
		window = min(window, max(now.Sub(*inc.LiveAt), time.Minute))
	}
	q := HealthQueries(t.Namespace, t.Name, fmt.Sprintf("%ds", int(window.Seconds())), inc.Symptom.Labels["alertname"])
	r := HealthResult{Checked: true, OK: true}
	val := func(name string) (float64, error) {
		res, err := src.Query(ctx, port.Query{Source: src.Name(), Expr: q[name], At: now, Name: "verify-health-" + name})
		if err != nil || res.Value == nil || math.IsNaN(*res.Value) {
			return 0, err
		}
		return *res.Value, nil
	}
	names := func(name, label string) ([]string, float64, error) {
		if vs, ok := src.(vectorSource); ok {
			ss, err := vs.Vector(ctx, q[name], now)
			if err != nil {
				return nil, 0, err
			}
			var out []string
			total := 0.0
			for _, s := range ss {
				if s.Value > 0 && !math.IsNaN(s.Value) {
					out = append(out, s.Labels[label])
					total += s.Value
				}
			}
			sort.Strings(out)
			return out, total, nil
		}
		v, err := val(name)
		return nil, v, err
	}

	restarts, err := val("restarts")
	if err != nil {
		return r, fmt.Errorf("health restarts: %w", err)
	}
	if restarts >= 1 {
		f := i18n.T("vf.health.restarts", math.Round(restarts), window)
		if oom, err := val("oom"); err == nil && oom >= 1 {
			f += i18n.T("vf.health.oom")
		}
		r.Findings = append(r.Findings, f)
	}
	reasons, n, err := names("waiting", "reason")
	if err != nil {
		return r, fmt.Errorf("health waiting: %w", err)
	}
	if n >= 1 {
		r.Findings = append(r.Findings, i18n.T("vf.health.waiting", math.Round(n), strings.Join(reasons, ",")))
	}
	alerts, n, err := names("alerts", "alertname")
	if err != nil {
		return r, fmt.Errorf("health alerts: %w", err)
	}
	if n >= 1 {
		r.Findings = append(r.Findings, i18n.T("vf.health.alerts", strings.Join(alerts, ",")))
	}
	r.OK = len(r.Findings) == 0
	return r, nil
}

// healthApplies: the workload health check is for root fixes; a mitigation's best outcome is mitigated anyway and
// the root track follows it (design §6.7).
func healthApplies(inc port.Incident) bool {
	return inc.Proposal != nil && !IsMitigation(inc)
}
