// Package saturation: a platform-side scan of one namespace's workloads for resource saturation (design §6.18). When
// a burst of service-level incidents opens in a namespace and none of them is about the workload at fault — a database
// with too small resources only throttles or restarts slowly and raises no alert of its own — the cascade has no root
// to put first. This scan looks for one, read-only, with PromQL over cAdvisor / kube-state-metrics series:
//
//	cpu_throttled   share of CFS periods throttled over 5m           ≥ CPUThrottled (default 0.5)
//	restarts        container restarts over the window               ≥ 1 (and OOMKilled as the last reason → oom)
//	memory_near     working set / memory limit                       ≥ MemoryNear (default 0.9)
//	not_ready       Deployment / StatefulSet replicas unavailable    ≥ 1
//
// Each workload over a threshold is a Finding with the queries and values (they become the synthetic incident's
// evidence). Pods map to workloads by name (<deployment>-<rs hash>-<pod hash>, <statefulset>-<ordinal>).
package saturation

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// Querier: instant vector queries (prometheus.Source).
type Querier interface {
	Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error)
}

// Scanner: see the package doc.
type Scanner struct {
	Q            Querier
	Window       time.Duration // restarts are counted over this (default 15m)
	CPUThrottled float64       // default 0.5
	MemoryNear   float64       // default 0.9
}

// Signal: one threshold crossed.
type Signal struct {
	Name  string // cpu_throttled | restarts | oom | memory_near | not_ready
	Value float64
	Query string
}

// Finding: a saturated workload.
type Finding struct {
	Workload string
	Signals  []Signal
}

var nsRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

var (
	podRSRe  = regexp.MustCompile(`^(.+)-[a-z0-9]{8,10}-[a-z0-9]{5}$`)
	podOrdRe = regexp.MustCompile(`^(.+)-[0-9]+$`)
)

// Workload of a pod name ("" = not recognisable).
func Workload(pod string) string {
	if m := podRSRe.FindStringSubmatch(pod); m != nil {
		return m[1]
	}
	if m := podOrdRe.FindStringSubmatch(pod); m != nil {
		return m[1]
	}
	return ""
}

// Scan the namespace at at.
func (s *Scanner) Scan(ctx context.Context, ns string, at time.Time) ([]Finding, error) {
	if !nsRe.MatchString(ns) {
		return nil, fmt.Errorf("saturation: bad namespace %q", ns)
	}
	w, cpuT, memT := s.Window, s.CPUThrottled, s.MemoryNear
	if w <= 0 {
		w = 15 * time.Minute
	}
	if cpuT <= 0 {
		cpuT = 0.5
	}
	if memT <= 0 {
		memT = 0.9
	}
	win := strconv.Itoa(int(w/time.Minute)) + "m"
	n := strconv.Quote(ns)
	checks := []struct {
		name, expr, by string
		min            float64
	}{
		{"cpu_throttled", `sum by (pod) (rate(container_cpu_cfs_throttled_periods_total{namespace=` + n + `,container!=""}[5m])) / ` +
			`sum by (pod) (rate(container_cpu_cfs_periods_total{namespace=` + n + `,container!=""}[5m]))`, "pod", cpuT},
		{"restarts", `sum by (pod) (increase(kube_pod_container_status_restarts_total{namespace=` + n + `}[` + win + `]))`, "pod", 1},
		{"oom", `max by (pod) (kube_pod_container_status_last_terminated_reason{namespace=` + n + `,reason="OOMKilled"})`, "pod", 1},
		{"memory_near", `max by (pod) (sum by (pod, container) (container_memory_working_set_bytes{namespace=` + n + `,container!=""}) / ` +
			`sum by (pod, container) (kube_pod_container_resource_limits{namespace=` + n + `,resource="memory"}))`, "pod", memT},
		{"not_ready", `max by (deployment) (kube_deployment_status_replicas_unavailable{namespace=` + n + `})`, "deployment", 1},
		{"not_ready", `max by (statefulset) (kube_statefulset_status_replicas{namespace=` + n + `} - kube_statefulset_status_replicas_ready{namespace=` + n + `})`, "statefulset", 1},
	}
	byW := map[string]map[string]Signal{}
	for _, c := range checks {
		ss, err := s.Q.Vector(ctx, c.expr, at)
		if err != nil {
			return nil, fmt.Errorf("saturation %s: %w", c.name, err)
		}
		for _, x := range ss {
			if x.Value < c.min {
				continue
			}
			wl := x.Labels[c.by]
			if c.by == "pod" {
				wl = Workload(wl)
			}
			if wl == "" {
				continue
			}
			if byW[wl] == nil {
				byW[wl] = map[string]Signal{}
			}
			if old, ok := byW[wl][c.name]; !ok || x.Value > old.Value {
				byW[wl][c.name] = Signal{Name: c.name, Value: x.Value, Query: c.expr}
			}
		}
	}
	var out []Finding
	for wl, sigs := range byW {
		f := Finding{Workload: wl}
		for _, sg := range sigs {
			f.Signals = append(f.Signals, sg)
		}
		sort.Slice(f.Signals, func(i, j int) bool { return f.Signals[i].Name < f.Signals[j].Name })
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Workload < out[j].Workload })
	return out, nil
}

// Text: the finding as evidence text.
func (f Finding) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Platform scan (a burst of service-level incidents in this namespace, none about this workload): %s crosses resource-saturation thresholds:\n", f.Workload)
	for _, s := range f.Signals {
		fmt.Fprintf(&b, "  %s = %.3g    (query: %s)\n", s.Name, s.Value, s.Query)
	}
	b.WriteString("This incident is synthetic: no alert fired for this workload. Check whether its saturation explains the callers' failures.\n")
	return b.String()
}

// Names: the signal names, "+"-joined.
func (f Finding) Names() string {
	var n []string
	for _, s := range f.Signals {
		n = append(n, s.Name)
	}
	return strings.Join(n, "+")
}
