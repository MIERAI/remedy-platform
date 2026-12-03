// Package siblings: a port.ContextProvider that tells the diagnoser about the OTHER workloads of the symptom's
// namespace when they show trouble at the same time (design §6.15): an error counter of another workload rising
// since the symptom started, or another workload's throughput collapsed against its usual level. A dependency the
// workloads share (a database, a queue, the network) often fails them all at once, and the alert fires on just one
// of them — the model, looking at the alert's target only, never asked about the worker whose errors were rising
// (zoo A/B, 12-03: both models missed it).
//
// Generic: the metrics are found by name pattern (configurable regular expressions over __name__, defaults
// below), per workload derived from the pod name (Deployment / StatefulSet / DaemonSet naming); nothing knows any
// application. Every query is a read-only instant query at a fixed time: the symptom's evaluation time
// (contract.AnnotationEvalAt) and fixed offsets from the symptom start, so a replay over a TSDB copy gets the same
// answer as live.
//
//	names       group by (__name__) ({namespace="<ns>",__name__=~"<errors>|<throughput>",__name__!~"<exclude>"})  at eval
//	errors now  sum by (workload) (increase(<counter>{namespace="<ns>"}[<window>]))                   at eval
//	errors before  the same                                                                            at start − gap
//	rate now    sum by (workload) (rate(<counter>{namespace="<ns>"}[2m]))                             at eval
//	rate usual  quantile_over_time(0.5, (sum by (workload) (rate(<counter>[5m])))[<baseline>:1m])    at start − gap
//
// Rising errors: now ≥ MinErrors and now > 2 × before. Stalled throughput: usual ≥ MinRate and now ≤ 5% of usual (a collapse, not a dip).
// The document (annotation remedy.siblings) is written only when some other workload shows one of the two: an
// irrelevant document is not free (design §6.13: facts unrelated to the symptom steered qwen off course). Labels
// are always written (rules read $label_…).
package siblings

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// Labels and the annotation written on the symptom.
const (
	LabelErrors  = "remedy_sibling_errors"  // other workloads whose error counters rise ("none" = none; "" = not looked up)
	LabelStalled = "remedy_sibling_stalled" // other workloads whose throughput collapsed
	Annotation   = "remedy.siblings"
)

// Defaults.
const (
	// DefaultErrors / DefaultThroughput: counter names (regular expressions over __name__, anchored).
	DefaultErrors     = `.+_(errors|error|failures|failed|exceptions|panics)_total`
	DefaultThroughput = `.+_(processed|handled|completed|consumed|succeeded|jobs|messages|events|items|batches)_total`
	// DefaultExclude: infrastructure counters (cAdvisor, kube-state-metrics, kubelet, Go runtime, …): they describe
	// containers, not the application's work (container_memory_failures_total counts page faults and always rises).
	DefaultExclude    = `(container|kube|kubelet|node|prober|apiserver|go|process|promhttp|scrape|prometheus|grpc_server_handled|storage)_.+`
	DefaultWindow     = 5 * time.Minute  // minimum error window (it reaches back to the symptom start, ≤ MaxWindow)
	MaxWindow         = 30 * time.Minute //
	DefaultBaseline   = time.Hour
	DefaultGap        = 15 * time.Minute
	DefaultMaxMetrics = 12
	MinErrors         = 1.0
	MinRate           = 0.05 // per second: below this "usual" means idle
	StallRatio        = 0.05
)

// Vectorer: instant vector queries with labels (prometheus.Source).
type Vectorer interface {
	Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error)
}

// Provider: see the package doc. Zero values mean the defaults.
type Provider struct {
	Src        Vectorer
	Errors     string // regex over __name__
	Throughput string // regex over __name__
	Exclude    string // regex over __name__ (default DefaultExclude)
	Window     time.Duration
	Baseline   time.Duration
	Gap        time.Duration
	MaxMetrics int
}

var dnsRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

func or[T comparable](v, d T) T {
	var zero T
	if v == zero {
		return d
	}
	return v
}

// Finding: one other workload's trouble.
type Finding struct {
	Workload string
	Metric   string
	Kind     string // errors | stalled
	Now      float64
	Before   float64 // errors: the same window before the symptom; stalled: the usual rate
	Window   time.Duration
}

// Facts: what the provider found for one symptom.
type Facts struct {
	Findings []Finding
	Metrics  []string // the counters looked at
	At       time.Time
}

// workloadOf: the PromQL wrapper adding a "workload" label derived from "pod" (StatefulSet <name>-<n>, then
// Deployment <name>-<hash>-<5> / DaemonSet, Job <name>-<5>; generated parts use Kubernetes' safe alphabet: no vowels).
func workloadOf(inner string) string {
	return fmt.Sprintf(`sum by (workload) (label_replace(label_replace(%s, "workload", "$1", "pod", "^(.+)-[0-9]+$"), "workload", "$1", "pod", "^(.+?)(?:-[bcdfghjklmnpqrstvwxz2456789]{6,10})?-[bcdfghjklmnpqrstvwxz2456789]{5}$"))`, inner)
}

// Queries for one counter (exported for docs and tests).
func Queries(ns, metric string, window, baseline time.Duration) (errs, rateNow, rateUsual string) {
	sel := fmt.Sprintf(`%s{namespace=%q}`, metric, ns)
	errs = workloadOf(fmt.Sprintf(`increase(%s[%ds])`, sel, int(window.Seconds())))
	rateNow = workloadOf(fmt.Sprintf(`rate(%s[2m])`, sel))
	rateUsual = fmt.Sprintf(`quantile_over_time(0.5, (%s)[%ds:1m])`, workloadOf(fmt.Sprintf(`rate(%s[5m])`, sel)), int(baseline.Seconds()))
	return errs, rateNow, rateUsual
}

// Enrich implements port.ContextProvider.
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	ns, name := s.Target.Namespace, s.Target.Name
	if ns == "" || !dnsRe.MatchString(ns) || s.StartsAt.IsZero() {
		return nil
	}
	f, err := p.Facts(ctx, ns, name, s.StartsAt, contract.EvalAt(*s))
	if err != nil {
		return fmt.Errorf("siblings: %w", err)
	}
	labels := make(map[string]string, len(s.Target.Labels)+2)
	for k, v := range s.Target.Labels {
		labels[k] = v
	}
	labels[LabelErrors], labels[LabelStalled] = f.list("errors"), f.list("stalled")
	s.Target.Labels = labels
	ann := make(map[string]string, len(s.Annotations)+1)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	delete(ann, Annotation)
	if len(f.Findings) > 0 {
		ann[Annotation] = f.Text(ns, name)
	}
	s.Annotations = ann
	return nil
}

func (f Facts) list(kind string) string {
	seen := map[string]bool{}
	var out []string
	for _, x := range f.Findings {
		if x.Kind == kind && !seen[x.Workload] {
			seen[x.Workload] = true
			out = append(out, x.Workload)
		}
	}
	if len(out) == 0 {
		return "none"
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// Facts runs the queries. eval zero = the start (no evaluation time).
func (p *Provider) Facts(ctx context.Context, ns, target string, start, eval time.Time) (Facts, error) {
	if eval.IsZero() || eval.Before(start) {
		eval = start
	}
	errRe, tpRe := or(p.Errors, DefaultErrors), or(p.Throughput, DefaultThroughput)
	cErr, err := regexp.Compile("^(?:" + errRe + ")$")
	if err != nil {
		return Facts{}, fmt.Errorf("errors pattern: %w", err)
	}
	cTp, err := regexp.Compile("^(?:" + tpRe + ")$")
	if err != nil {
		return Facts{}, fmt.Errorf("throughput pattern: %w", err)
	}
	out := Facts{At: eval}
	ex := or(p.Exclude, DefaultExclude)
	if _, err := regexp.Compile(ex); err != nil {
		return Facts{}, fmt.Errorf("exclude pattern: %w", err)
	}
	names, err := p.Src.Vector(ctx, fmt.Sprintf(`group by (__name__) ({namespace=%q,__name__=~%q,__name__!~%q})`, ns, errRe+"|"+tpRe, ex), eval)
	if err != nil {
		return out, err
	}
	for _, s := range names {
		if n := s.Labels["__name__"]; n != "" {
			out.Metrics = append(out.Metrics, n)
		}
	}
	sort.Strings(out.Metrics)
	if m := or(p.MaxMetrics, DefaultMaxMetrics); len(out.Metrics) > m {
		out.Metrics = out.Metrics[:m]
	}
	// the error window reaches back to the symptom start (plus the minimum), bounded
	window := min(max(eval.Sub(start)+or(p.Window, DefaultWindow), or(p.Window, DefaultWindow)), MaxWindow)
	window = window.Truncate(time.Second)
	gap, baseline := or(p.Gap, DefaultGap), or(p.Baseline, DefaultBaseline)
	before := start.Add(-gap)
	for _, m := range out.Metrics {
		qe, qn, qu := Queries(ns, m, window, baseline)
		switch {
		case cErr.MatchString(m):
			now, err := p.byWorkload(ctx, qe, eval)
			if err != nil {
				return out, err
			}
			was, err := p.byWorkload(ctx, qe, before)
			if err != nil {
				return out, err
			}
			for w, v := range now {
				if w == target || w == "" || v < MinErrors || v <= 2*was[w] {
					continue
				}
				out.Findings = append(out.Findings, Finding{Workload: w, Metric: m, Kind: "errors", Now: v, Before: was[w], Window: window})
			}
		case cTp.MatchString(m):
			now, err := p.byWorkload(ctx, qn, eval)
			if err != nil {
				return out, err
			}
			usual, err := p.byWorkload(ctx, qu, before)
			if err != nil {
				return out, err
			}
			for w, u := range usual {
				if w == target || w == "" || u < MinRate || now[w] > StallRatio*u {
					continue
				}
				out.Findings = append(out.Findings, Finding{Workload: w, Metric: m, Kind: "stalled", Now: now[w], Before: u})
			}
		}
	}
	sort.Slice(out.Findings, func(i, j int) bool {
		a, b := out.Findings[i], out.Findings[j]
		if a.Workload != b.Workload {
			return a.Workload < b.Workload
		}
		return a.Metric < b.Metric
	})
	return out, nil
}

func (p *Provider) byWorkload(ctx context.Context, q string, at time.Time) (map[string]float64, error) {
	ss, err := p.Src.Vector(ctx, q, at)
	if err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for _, s := range ss {
		if math.IsNaN(s.Value) || math.IsInf(s.Value, 0) {
			continue
		}
		out[s.Labels["workload"]] += s.Value
	}
	return out, nil
}

// Text: the document for the AI.
func (f Facts) Text(ns, target string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Other workloads in namespace %s (not the alert's target %s) show trouble at the same time "+
		"(platform queries, read-only, at the diagnosis time %s):\n", ns, target, f.At.UTC().Format(time.RFC3339))
	for _, x := range f.Findings {
		switch x.Kind {
		case "errors":
			fmt.Fprintf(&b, "  %s: %s +%s in the last %s (the same window before the symptom: +%s)\n", x.Workload, x.Metric, num(x.Now), x.Window, num(x.Before))
		case "stalled":
			fmt.Fprintf(&b, "  %s: %s %s/s now, usually %s/s (the median minute of the hour before the symptom)\n", x.Workload, x.Metric, num(x.Now), num(x.Before))
		}
	}
	b.WriteString("How to read it: these are facts about OTHER workloads, not evidence about the target by themselves. When they " +
		"fail at the same time as the target, look for what they share — a dependency they all use (database, queue, cache, " +
		"DNS, network policy) — and check it with your own queries (claims must be queries) before concluding about the " +
		"target alone; when the target's own signals explain the symptom, these may be its consequence. The counter names come " +
		"from the applications; only their movement is evidence, not their names.\n")
	return b.String()
}

func num(v float64) string {
	return strconv.FormatFloat(math.Round(v*1000)/1000, 'g', -1, 64)
}
