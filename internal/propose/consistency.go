package propose

// Symptom / action consistency (design §6.6「修法和症状对得上」): before a change becomes a PR, the platform
// checks with its own read-only queries that the target shows the signal the change acts on — a memory raise
// needs an OOM kill or memory near its limit, a CPU raise or more replicas need CPU saturation, a probe change
// needs restarts or unready pods. A change whose signal is absent (a CPU / latency symptom answered with more
// memory) is reported, not proposed. Rollbacks are checked elsewhere (the recent-change record).
//
// Each check: any of its alternatives holding is enough. Queries are templated like verify ($namespace, $name,
// $label_<k>) and evaluated now (the symptom is still there: the incident is open).

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

// SignalCheck: one alternative of a consistency check.
type SignalCheck struct {
	Source string `yaml:"source" json:"source"`
	Query  string `yaml:"query" json:"query"`
	Expect string `yaml:"expect" json:"expect"`
	What   string `yaml:"what" json:"what"` // the signal in words (Chinese), for the report
}

// Consistency: the checks by signal key.
type Consistency struct {
	Sources port.Sources
	// Checks: signal key (memory | cpu | probe) → alternatives. Missing key = not checked.
	Checks map[string][]SignalCheck
}

// pods: a workload's pods (Deployment / Rollout ReplicaSet pods, StatefulSet ordinals; not other workloads with
// the same prefix).
const pods = `pod=~"$name-([a-z0-9]+-[a-z0-9]+|[0-9]+)"`

// DefaultConsistency: kube-state-metrics + cAdvisor (kube-prometheus-stack) checks against source.
func DefaultConsistency(source string) map[string][]SignalCheck {
	sel := `namespace="$namespace",` + pods
	cpu := []SignalCheck{
		{source, `sum(rate(container_cpu_cfs_throttled_periods_total{` + sel + `,container!=""}[5m])) / sum(rate(container_cpu_cfs_periods_total{` + sel + `,container!=""}[5m]))`, "> 0.1", i18n.T("sig.cpu-throttled")},
		{source, `max(sum by (pod) (rate(container_cpu_usage_seconds_total{` + sel + `,container!=""}[5m])) / sum by (pod) (kube_pod_container_resource_limits{` + sel + `,resource="cpu"}))`, "> 0.8", i18n.T("sig.cpu-near-limit")},
	}
	return map[string][]SignalCheck{
		"memory": {
			{source, `max(kube_pod_container_status_last_terminated_reason{` + sel + `,reason="OOMKilled"})`, "> 0", i18n.T("sig.oomkilled")},
			{source, `max(container_memory_working_set_bytes{` + sel + `,container!="",container!="POD"} / on(namespace, pod, container) group_left() kube_pod_container_resource_limits{` + sel + `,resource="memory"})`, "> 0.85", i18n.T("sig.mem-near-limit")},
		},
		"cpu": cpu,
		"probe": {
			{source, `(sum(increase(kube_pod_container_status_restarts_total{` + sel + `}[15m])) or vector(0)) + (sum(kube_pod_status_ready{` + sel + `,condition="false"}) or vector(0))`, "> 0", i18n.T("sig.restarts")},
		},
	}
}

// Signals: the signal keys a change acts on (sorted): set-resources → memory and / or cpu by the fields it
// changes, set-replicas / scale-out → cpu (more replicas for saturated pods), set-probe → probe.
func Signals(c contract.FixSpec) []string {
	if c.Plugin != "gitops" {
		return nil
	}
	set := map[string]bool{}
	switch c.Op {
	case "set-resources":
		for k := range c.Fields {
			switch {
			case strings.HasSuffix(k, ".memory"):
				set["memory"] = true
			case strings.HasSuffix(k, ".cpu"):
				set["cpu"] = true
			}
		}
	case "set-replicas", "scale-out":
		set["cpu"] = true
	case "set-probe", "restore-probe":
		set["probe"] = true
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Check: "" when the target shows every signal the change acts on, else why not (Chinese). A query error is
// an error (retried), not a pass.
func (c *Consistency) Check(ctx context.Context, s contract.Symptom, change contract.FixSpec) (string, error) {
	if c == nil {
		return "", nil
	}
	for _, sig := range Signals(change) {
		alts := c.Checks[sig]
		if len(alts) == 0 {
			continue
		}
		var seen []string
		ok := false
		for _, a := range alts {
			src, found := c.Sources.Get(a.Source)
			if !found {
				return "", fmt.Errorf("consistency: unknown source %q", a.Source)
			}
			q := verify.Template(a.Query, s)
			res, err := src.Query(ctx, port.Query{Source: a.Source, Expr: q, Name: "consistency-" + sig})
			if err != nil {
				return "", fmt.Errorf("consistency %s: %w", sig, err)
			}
			h, _, err := verify.Holds(res.Value, a.Expect)
			if err != nil {
				return "", fmt.Errorf("consistency %s: %w", sig, err)
			}
			got := i18n.T("sig.no-data")
			if res.Value != nil {
				got = fmt.Sprintf("%.3g", *res.Value)
			}
			seen = append(seen, fmt.Sprintf("%s: %s", a.What, got))
			if h {
				ok = true
				break
			}
		}
		if !ok {
			return i18n.T("sig.mismatch", change.Plugin, change.Op, signalName(sig), strings.Join(seen, "; ")), nil
		}
	}
	return "", nil
}

func signalName(sig string) string {
	switch sig {
	case "memory":
		return i18n.T("sig.name.memory")
	case "cpu":
		return "CPU"
	case "probe":
		return i18n.T("sig.name.probe")
	}
	return sig
}

// Category ↔ signal (design §6.13): a traffic_spike conclusion needs the platform's own load fact to agree — the
// request rate when the diagnosis ran (signals context, target label remedy_load_ratio_now) at least 1.5x its usual
// level. The model sometimes reads a surge that already ended (x485 at the symptom start, x1 now) as the cause.
// No label (signals not configured, no request metric) = not checked.
const (
	categoryTrafficSpike = "traffic_spike"
	labelLoadRatioNow    = "remedy_load_ratio_now" // context/signals.LabelLoadRatioNow
	minSpikeRatio        = 1.5
)

// CheckCategory: "" when the conclusion's category agrees with the platform's facts, else why not (Chinese).
func (c *Consistency) CheckCategory(s contract.Symptom, category string) string {
	if c == nil || category != categoryTrafficSpike {
		return ""
	}
	r, err := strconv.ParseFloat(s.Target.Labels[labelLoadRatioNow], 64)
	if err != nil || math.IsNaN(r) || r >= minSpikeRatio {
		return ""
	}
	return i18n.T("sig.category-mismatch", r, minSpikeRatio)
}
