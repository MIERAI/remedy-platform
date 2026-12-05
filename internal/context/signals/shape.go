package signals

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/recentchange"
)

// The shape of the load (heldout-v2 feedback): two facts that decide between the load fixes.
//
//   - skew: the busiest pod's CPU against the median pod's (≥ 3 pods: max / median; 2 pods: max / min). One pod hot
//     while the others idle is a hotspot (sticky sessions, a hot key, affinity): more replicas or more CPU per pod do
//     not help — report only.
//   - backlog: a queue / backlog / lag / pending gauge of the workload that grew over the last 15 minutes (now ≥ 2 ×
//     its value 15 minutes earlier, and above 10): the work arrives faster than it is processed — more replicas
//     (set-replicas), not more CPU per pod.
const (
	LabelLoadSkew        = "remedy_load_skew"       // max / median per-pod CPU ("" = fewer than 2 pods or no data)
	LabelBacklogGrowing  = "remedy_backlog_growing" // 1 = a backlog gauge of the workload grew (0 = none grew, "" = none found)
	LabelBacklogMetric   = "remedy_backlog_metric"  // its metric name
	backlogNames         = `.*(queue|backlog|lag|pending|waiting)[a-z_]*`
	backlogMinValue      = 10.0
	backlogGrowth        = 2.0
	backlogWindowMinutes = 15
)

// Shape: the skew and backlog facts of one workload at at.
type Shape struct {
	Skew          *float64
	Pods          int
	BacklogSeen   bool
	BacklogGrows  bool
	BacklogMetric string
	BacklogNow    float64
	BacklogBefore float64
}

// Shape reads both facts.
func (p *Provider) Shape(ctx context.Context, ns, name string, at time.Time) (Shape, error) {
	var sh Shape
	sel := recentchange.Selector(ns, name)
	cpu := fmt.Sprintf(`sum by (pod) (rate(container_cpu_usage_seconds_total{%s,container!=""}[5m]))`, sel)
	ss, err := p.Src.Vector(ctx, cpu, at)
	if err != nil {
		return sh, err
	}
	var v []float64
	for _, x := range ss {
		if !math.IsNaN(x.Value) {
			v = append(v, x.Value)
		}
	}
	sort.Float64s(v)
	sh.Pods = len(v)
	if len(v) >= 2 {
		base := v[len(v)/2]
		if len(v) == 2 {
			base = v[0]
		}
		if base < 0.001 { // idle pods: compare with a floor of 1m CPU
			base = 0.001
		}
		r := v[len(v)-1] / base
		sh.Skew = &r
	}
	gauge := fmt.Sprintf(`max by (__name__) ({__name__=~%q,%s})`, backlogNames, sel)
	now, err := p.Src.Vector(ctx, gauge, at)
	if err != nil {
		return sh, err
	}
	before, err := p.Src.Vector(ctx, gauge, at.Add(-backlogWindowMinutes*time.Minute))
	if err != nil {
		return sh, err
	}
	prev := map[string]float64{}
	for _, x := range before {
		prev[x.Labels["__name__"]] = x.Value
	}
	names := make([]string, 0, len(now))
	byName := map[string]float64{}
	for _, x := range now {
		n := x.Labels["__name__"]
		names = append(names, n)
		byName[n] = x.Value
	}
	sort.Strings(names)
	for _, n := range names {
		sh.BacklogSeen = true
		cur, old := byName[n], prev[n]
		if cur >= backlogMinValue && cur >= backlogGrowth*math.Max(old, 1) {
			sh.BacklogGrows, sh.BacklogMetric, sh.BacklogNow, sh.BacklogBefore = true, n, cur, old
			break
		}
	}
	return sh, nil
}

func (sh Shape) labels(l map[string]string) {
	l[LabelLoadSkew] = ""
	if sh.Skew != nil {
		l[LabelLoadSkew] = strconv.FormatFloat(math.Round(*sh.Skew*100)/100, 'f', -1, 64)
	}
	l[LabelBacklogGrowing], l[LabelBacklogMetric] = "", ""
	if sh.BacklogSeen {
		l[LabelBacklogGrowing] = "0"
	}
	if sh.BacklogGrows {
		l[LabelBacklogGrowing], l[LabelBacklogMetric] = "1", sh.BacklogMetric
	}
}

func (sh Shape) text() string {
	t := ""
	if sh.Skew != nil {
		t += fmt.Sprintf("Per-pod CPU skew (busiest pod / median pod, %d pods): %.1f", sh.Pods, *sh.Skew)
		if *sh.Skew >= 3 {
			t += " — one pod carries the load (hotspot: sticky sessions, a hot key, affinity); more replicas or more CPU per pod will not help."
		}
		t += "\n"
	}
	if sh.BacklogGrows {
		t += fmt.Sprintf("Backlog %s grew from %.0f to %.0f in %dm: work arrives faster than it is processed — more replicas, not more CPU per pod.\n",
			sh.BacklogMetric, sh.BacklogBefore, sh.BacklogNow, backlogWindowMinutes)
	}
	return t
}

// notable: a hotspot (skew ≥ 3) or a growing backlog.
func (sh Shape) notable() bool { return sh.BacklogGrows || (sh.Skew != nil && *sh.Skew >= HotspotSkew) }

// HotspotSkew: busiest / median per-pod CPU from which the load is a hotspot.
const HotspotSkew = 3.0
