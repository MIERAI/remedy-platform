package verifycheck

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/verify"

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

// HealthQueries: the checks for a target (exported for docs and tests). window is a PromQL duration.
func HealthQueries(ns, name, window, triggerAlert string) map[string]string {
	sel := fmt.Sprintf(`namespace=%q,pod=~%q`, ns, verify.PodRegex(name))
	other := fmt.Sprintf(`alertstate="firing",namespace=%q,alertname!~"Watchdog|InfoInhibitor",severity!="none"`, ns)
	if triggerAlert != "" {
		other += fmt.Sprintf(`,alertname!=%q`, triggerAlert)
	}
	return map[string]string{
		"restarts": fmt.Sprintf(`sum(increase(kube_pod_container_status_restarts_total{%s}[%s]))`, sel, window),
		"waiting":  fmt.Sprintf(`sum by (reason) (kube_pod_container_status_waiting_reason{%s,reason=~%q})`, sel, failingWaitReasons),
		"oom":      fmt.Sprintf(`sum(kube_pod_container_status_last_terminated_reason{%s,reason="OOMKilled"})`, sel),
		"alerts": fmt.Sprintf(`count by (alertname) (ALERTS{%s,pod=~%q} or ALERTS{%s,deployment=%q} or ALERTS{%s,statefulset=%q} or ALERTS{%s,daemonset=%q})`,
			other, verify.PodRegex(name), other, name, other, name, other, name),
	}
}

// vectorSource: a source that returns every series (prometheus.Source).
type vectorSource interface {
	Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error)
}

// Check evaluates the health of inc's target at now. Targets that are not Kubernetes workloads are not checked.
func (h *Health) Check(ctx context.Context, src port.Source, inc port.Incident, now time.Time) (verify.HealthResult, error) {
	t := inc.Symptom.Target
	if t.Namespace == "" || t.Name == "" || (t.Kind != "k8s-workload" && t.Kind != "factory-api") {
		return verify.HealthResult{OK: true}, nil
	}
	r, err := h.check(ctx, src, inc, t.Namespace, t.Name, now)
	if err != nil {
		return r, err
	}
	// a revert of an upstream workload's commit (action_policy.revert_upstream): the reverted workload must be healthy
	// too (a revert that breaks it is not a resolution of the symptom it was for)
	if up, ok := upstreamOf(inc); ok {
		u, err := h.check(ctx, src, inc, t.Namespace, up, now)
		if err != nil {
			return r, err
		}
		for _, f := range u.Findings {
			r.Findings = append(r.Findings, i18n.T("vf.health.upstream", up, f))
		}
		r.OK = len(r.Findings) == 0
	}
	return r, nil
}

// upstreamOf: the workload a revert-change was redirected to (the proposal's target, another workload of the
// symptom's namespace); false for every other proposal.
func upstreamOf(inc port.Incident) (string, bool) {
	p, t := inc.Proposal, inc.Symptom.Target
	if p == nil || p.Change.Op != "revert-change" || p.Target.Kind != "k8s-workload" || p.Target.Name == "" ||
		p.Target.Name == t.Name || p.Target.Namespace != t.Namespace {
		return "", false
	}
	return p.Target.Name, true
}

// check: the health checks of one workload of the symptom's namespace.
func (h *Health) check(ctx context.Context, src port.Source, inc port.Incident, ns, workload string, now time.Time) (verify.HealthResult, error) {
	window := h.Window
	if window <= 0 {
		window = DefaultHealthWindow
	}
	if inc.LiveAt != nil { // restarts before the fix went live are the symptom it fixed, not a new one
		window = min(window, max(now.Sub(*inc.LiveAt), time.Minute))
	}
	q := HealthQueries(ns, workload, fmt.Sprintf("%ds", int(window.Seconds())), inc.Symptom.Labels["alertname"])
	r := verify.HealthResult{Checked: true, OK: true}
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
