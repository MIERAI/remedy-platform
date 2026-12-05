// Package signals: a port.ContextProvider that gives the diagnoser and the rule engine two facts about the
// symptom's target workload that the model kept missing in the fault zoo (design §6.13):
//
//   - load: how much higher the request rate is than usual. A CPU-saturated workload whose traffic is many
//     times its baseline is a traffic spike (fix: more replicas), one whose traffic is flat is saturated from
//     inside (fix: CPU limit / the code). Without this number the model always chose the CPU limit.
//   - probes: the kubelet's probe results for the target's containers (prober_probe_total). A liveness probe
//     that fails while the readiness probe of the same container succeeds points at the liveness probe itself.
//
// Every query is a read-only instant query evaluated at fixed times derived from the symptom start, or without a
// time ("now": live = when the diagnosis runs; a replay's proxy pins it to the live diagnosis time), so a replay
// over a TSDB copy gets the same answer as the live run:
//
//	rate      <requests, window 5m>                                    at start        (default: rate of http_requests_total)
//	baseline  quantile_over_time(0.5, (<requests, 5m>)[<baseline>:1m]) at start − gap  (the median minute of the usual hour)
//	now       max_over_time((<requests, window 1m>)[3m:30s])           now             (the busiest 1m rate of the last 3 minutes)
//	replicas  kube_deployment_spec_replicas / kube_statefulset_replicas at start
//	probes    sum by (probe_type, result) (increase(prober_probe_total{…}[<probe window>])) at start
//
// Baseline = the median of the hour before (default: 1h ending 15m before the start): neither a quiet stretch
// (another fault, a restart) nor an earlier burst shorter than half the hour moves it — the zoo had both (an api
// dip of 20 minutes; a previous spike of 21 minutes that made the hour's peak 2980 req/s against a usual 4.5).
// "now" must still be high: the tail of a burst that already ended can sit in the 5m rate at the start (zoo: x3.44
// on api two minutes after the spike stopped, its CPU saturated by something else). It is the busiest 1m rate of
// the last 3 minutes because an overloaded service serves in bursts (pods restarting, scrapes missing): its
// served rate jumps between ~0 and the full load from one minute to the next.
//
// Results go into target labels (Label* — rules read them as $label_…) and annotations (Annotation*) as text
// for the AI (documents load / probes). A missing metric leaves the label empty: a rule that needs it does not
// match, and the text says there was no data.
package signals

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/recentchange"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// Labels and annotations written on the symptom.
const (
	LabelLoadRate      = "remedy_load_rate"               // req/s at the symptom start (3 significant digits)
	LabelLoadBaseline  = "remedy_load_baseline"           // median req/s of the baseline window
	LabelLoadRatio     = "remedy_load_ratio"              // rate / baseline ("" when the baseline is too small)
	LabelLoadRateNow   = "remedy_load_rate_now"           // req/s when the diagnosis runs
	LabelLoadRatioNow  = "remedy_load_ratio_now"          // rate now / baseline
	LabelReplicas      = "remedy_load_replicas"           // desired replicas at the start (kube-state-metrics)
	LabelReplicasToFit = "remedy_load_replicas_suggested" // replicas for the observed ratio (see Suggest)

	LabelLivenessFailed  = "remedy_probe_liveness_failed"  // liveness probe failures in the probe window
	LabelLivenessOK      = "remedy_probe_liveness_ok"      // liveness successes
	LabelReadinessFailed = "remedy_probe_readiness_failed" // readiness failures
	LabelReadinessOK     = "remedy_probe_readiness_ok"     // readiness successes

	AnnotationLoad   = "remedy.load"
	AnnotationProbes = "remedy.probes"
)

// DefaultRequestCandidates: the request-rate families tried in order when Requests is not set — the first that has data
// for the target at the symptom start (or in the baseline window) is used: the Prometheus client convention, then the
// OpenTelemetry semantic conventions (HTTP server duration histogram, the collector's span metrics for SERVER spans,
// RPC server). $selector = namespace + the workload's pods; $service = the workload name as OTel service_name.
var DefaultRequestCandidates = []string{
	DefaultRequests,
	`sum(rate(http_server_request_duration_seconds_count{$selector}[$window]))`,
	`sum(rate(traces_span_metrics_calls_total{service_name="$service",span_kind="SPAN_KIND_SERVER"}[$window]))`,
	`sum(rate(http_server_request_duration_seconds_count{service_name="$service"}[$window]))`,
	`sum(rate(rpc_server_duration_milliseconds_count{service_name="$service"}[$window]))`,
}

// Defaults.
const (
	DefaultRequests    = `sum(rate(http_requests_total{$selector}[$window]))`
	DefaultWindow      = 5 * time.Minute
	DefaultBaseline    = time.Hour
	DefaultGap         = 15 * time.Minute
	DefaultProbeWindow = 10 * time.Minute
	DefaultMinBaseline = 0.05 // req/s: below this a ratio means nothing (new or idle service)
	// MaxStep: Suggest never multiplies the replicas by more than this in one step (a 1000x spike is not answered
	// with 1000x pods; a second round can scale again after the first one is verified).
	MaxStep     = 4
	MaxReplicas = 50 // the gitops plugin's bound
)

// Vectorer: instant vector queries with labels (prometheus.Source).
type Vectorer interface {
	Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error)
}

// Provider: see the package doc. Zero values mean the defaults.
type Provider struct {
	Src         Vectorer
	Requests    string        // query template: $selector (namespace + the workload's pods), $service, $window ("" = DefaultRequestCandidates)
	Window      time.Duration // rate window of the request query
	Baseline    time.Duration // length of the baseline window
	Gap         time.Duration // the baseline window ends this long before the symptom start
	ProbeWindow time.Duration
	MinBaseline float64
}

var dnsRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

func or[T comparable](v, d T) T {
	var zero T
	if v == zero {
		return d
	}
	return v
}

// Load: the request-rate facts of one target.
type Load struct {
	Rate, Baseline *float64
	Ratio          *float64
	// RateNow / RatioNow: the busiest 1m rate of the 3 minutes before the diagnosis (no time: Prometheus' now; a
	// replay pins it to the live diagnosis time). A spike that already ended is no traffic spike now.
	RateNow, RatioNow *float64
	Replicas          int // 0 = unknown
	Suggested         int // 0 = no suggestion
	RateQuery         string
	NowQuery          string
	BaselineQuery     string
	BaselineFrom      time.Time
	BaselineTo        time.Time
}

// Probes: kubelet probe results (sums over the target's containers) in the window before the start.
type Probes struct {
	LivenessFailed, LivenessOK, ReadinessFailed, ReadinessOK float64
	Seen                                                     bool // any prober series at all
	// AtDiagnosis: no probe failed in the window before the start, but some did before the evaluation time
	// (contract.AnnotationEvalAt): the result is the later window (a readiness probe that is wrong from the start
	// has failed only a few times when a pod-not-ready alert fires seconds after the pod was created).
	AtDiagnosis  bool
	At           time.Time
	PerContainer map[string]map[string]float64 // container → "Liveness/failed" → n
	Query        string
}

// Queries: the request-rate and baseline queries for a target with the configured template (Requests, else the first
// default candidate; exported for tests and docs).
func (p *Provider) Queries(ns, name string) (rate, baseline, now string) {
	return p.queriesFor(or(p.Requests, DefaultRequests), ns, name)
}

func (p *Provider) queriesFor(tpl, ns, name string) (rate, baseline, now string) {
	sel := recentchange.Selector(ns, name)
	r := func(window string) string {
		return strings.NewReplacer("$selector", sel, "$service", name, "$window", window).Replace(tpl)
	}
	rate = r(promDuration(or(p.Window, DefaultWindow)))
	baseline = fmt.Sprintf("quantile_over_time(0.5, (%s)[%s:1m])", rate, promDuration(or(p.Baseline, DefaultBaseline)))
	now = fmt.Sprintf("max_over_time((%s)[3m:30s])", r("1m"))
	return rate, baseline, now
}

// requestTemplate: the configured template, or the first default candidate with data for the target (at the start or
// in the baseline window); the first candidate when none has data (the text then says there was no data).
func (p *Provider) requestTemplate(ctx context.Context, ns, name string, at, baselineTo time.Time) (string, error) {
	if p.Requests != "" {
		return p.Requests, nil
	}
	for _, tpl := range DefaultRequestCandidates {
		qr, qb, _ := p.queriesFor(tpl, ns, name)
		v, err := p.scalar(ctx, qr, at)
		if err != nil {
			return "", err
		}
		if v != nil {
			return tpl, nil
		}
		if b, err := p.scalar(ctx, qb, baselineTo); err != nil {
			return "", err
		} else if b != nil {
			return tpl, nil
		}
	}
	return DefaultRequestCandidates[0], nil
}

func promDuration(d time.Duration) string {
	if d%time.Hour == 0 {
		return strconv.Itoa(int(d/time.Hour)) + "h"
	}
	return strconv.Itoa(int(math.Ceil(d.Minutes()))) + "m"
}

// Enrich implements port.ContextProvider. Targets without namespace / workload name are left alone.
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	ns, name := s.Target.Namespace, s.Target.Name
	if ns == "" || name == "" || !dnsRe.MatchString(ns) || !dnsRe.MatchString(name) || s.StartsAt.IsZero() {
		return nil
	}
	l, err := p.Load(ctx, ns, name, s.StartsAt)
	if err != nil {
		return fmt.Errorf("signals: %w", err)
	}
	pr, err := p.Probes(ctx, ns, name, s.StartsAt)
	if err != nil {
		return fmt.Errorf("signals: %w", err)
	}
	if ev := contract.EvalAt(*s); pr.LivenessFailed == 0 && pr.ReadinessFailed == 0 && ev.After(s.StartsAt) {
		later, err := p.Probes(ctx, ns, name, ev)
		if err != nil {
			return fmt.Errorf("signals: %w", err)
		}
		if later.LivenessFailed > 0 || later.ReadinessFailed > 0 {
			later.AtDiagnosis = true
			pr = later
		}
	}
	labels := make(map[string]string, len(s.Target.Labels)+9)
	for k, v := range s.Target.Labels {
		labels[k] = v
	}
	labels[LabelLoadRate], labels[LabelLoadBaseline], labels[LabelLoadRatio] = num(l.Rate), num(l.Baseline), num(l.Ratio)
	labels[LabelLoadRateNow], labels[LabelLoadRatioNow] = num(l.RateNow), num(l.RatioNow)
	labels[LabelReplicas], labels[LabelReplicasToFit] = intOrEmpty(l.Replicas), intOrEmpty(l.Suggested)
	for k, v := range map[string]float64{LabelLivenessFailed: pr.LivenessFailed, LabelLivenessOK: pr.LivenessOK,
		LabelReadinessFailed: pr.ReadinessFailed, LabelReadinessOK: pr.ReadinessOK} {
		labels[k] = ""
		if pr.Seen {
			labels[k] = strconv.FormatFloat(math.Round(v), 'f', -1, 64)
		}
	}
	s.Target.Labels = labels
	ann := make(map[string]string, len(s.Annotations)+2)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	// The documents only when they say something about this symptom (the labels are always set, for rules):
	// replay of db-down (an availability burn, traffic flat, probes fine) went from 3/3 to 1/3 + 1/3 with both
	// documents always present — the model chased restarts and limits instead of the dependency.
	delete(ann, AnnotationLoad)
	delete(ann, AnnotationProbes)
	if s.Kind == KindCPUThrottling || l.Notable() {
		ann[AnnotationLoad] = l.Text(ns, name, s.StartsAt, s.Kind == KindCPUThrottling)
	}
	if pr.LivenessFailed > 0 || pr.ReadinessFailed > 0 {
		ann[AnnotationProbes] = pr.Text(ns, name, pr.At, or(p.ProbeWindow, DefaultProbeWindow))
	}
	s.Annotations = ann
	return nil
}

// Load runs the request-rate queries for one target.
func (p *Provider) Load(ctx context.Context, ns, name string, at time.Time) (Load, error) {
	baselineTo := at.Add(-or(p.Gap, DefaultGap))
	tpl, err := p.requestTemplate(ctx, ns, name, at, baselineTo)
	if err != nil {
		return Load{}, err
	}
	qr, qb, qn := p.queriesFor(tpl, ns, name)
	l := Load{RateQuery: qr, BaselineQuery: qb, NowQuery: qn, BaselineTo: baselineTo}
	l.BaselineFrom = l.BaselineTo.Add(-or(p.Baseline, DefaultBaseline))
	if l.Rate, err = p.scalar(ctx, qr, at); err != nil {
		return l, err
	}
	if l.Baseline, err = p.scalar(ctx, qb, l.BaselineTo); err != nil {
		return l, err
	}
	if l.RateNow, err = p.scalar(ctx, qn, time.Time{}); err != nil {
		return l, err
	}
	ratio := func(v *float64) *float64 {
		if v == nil || l.Baseline == nil || *l.Baseline < or(p.MinBaseline, DefaultMinBaseline) {
			return nil
		}
		r := round3(*v / *l.Baseline)
		return &r
	}
	l.Ratio, l.RatioNow = ratio(l.Rate), ratio(l.RateNow)
	sel := fmt.Sprintf(`namespace=%q`, ns)
	qrep := fmt.Sprintf(`max(kube_deployment_spec_replicas{%s,deployment=%q}) or max(kube_statefulset_replicas{%s,statefulset=%q})`, sel, name, sel, name)
	if v, err := p.scalar(ctx, qrep, at); err != nil {
		return l, err
	} else if v != nil && *v >= 1 {
		l.Replicas = int(*v)
	}
	if l.Ratio != nil && l.RatioNow != nil && l.Replicas > 0 {
		l.Suggested = Suggest(l.Replicas, math.Min(*l.Ratio, *l.RatioNow)) // the lower of the two: no more than both support
	}
	return l, nil
}

// Suggest: replicas for a load ratio — the current count times the ratio rounded up, at least 2x and at most
// MaxStep x in one step, never above MaxReplicas. Below a ratio of 1.5 there is no suggestion (0): the load did
// not grow enough for replicas to be the answer.
func Suggest(replicas int, ratio float64) int {
	if replicas < 1 || ratio < 1.5 || math.IsNaN(ratio) {
		return 0
	}
	f := math.Min(math.Max(math.Ceil(ratio), 2), MaxStep)
	n := int(math.Min(float64(replicas)*f, MaxReplicas))
	if n <= replicas {
		return 0
	}
	return n
}

// Probes runs the prober query for one target.
func (p *Provider) Probes(ctx context.Context, ns, name string, at time.Time) (Probes, error) {
	q := fmt.Sprintf(`sum by (container, probe_type, result) (increase(prober_probe_total{%s}[%s]))`,
		recentchange.Selector(ns, name), promDuration(or(p.ProbeWindow, DefaultProbeWindow)))
	out := Probes{Query: q, PerContainer: map[string]map[string]float64{}, At: at}
	ss, err := p.Src.Vector(ctx, q, at)
	if err != nil {
		return out, err
	}
	for _, s := range ss {
		if math.IsNaN(s.Value) {
			continue
		}
		out.Seen = true
		c := s.Labels["container"]
		if out.PerContainer[c] == nil {
			out.PerContainer[c] = map[string]float64{}
		}
		out.PerContainer[c][s.Labels["probe_type"]+"/"+s.Labels["result"]] += s.Value
		switch s.Labels["probe_type"] + "/" + s.Labels["result"] {
		case "Liveness/failed":
			out.LivenessFailed += s.Value
		case "Liveness/successful":
			out.LivenessOK += s.Value
		case "Readiness/failed":
			out.ReadinessFailed += s.Value
		case "Readiness/successful":
			out.ReadinessOK += s.Value
		}
	}
	return out, nil
}

// scalar: the first sample's value (nil = no data).
func (p *Provider) scalar(ctx context.Context, q string, at time.Time) (*float64, error) {
	ss, err := p.Src.Vector(ctx, q, at)
	if err != nil {
		return nil, err
	}
	for _, s := range ss {
		if !math.IsNaN(s.Value) && !math.IsInf(s.Value, 0) {
			v := s.Value
			return &v, nil
		}
	}
	return nil, nil
}

// Text: the load facts for the AI (document load).
// Notable: the request rate is well above its usual level at the start or now (≥ 1.5x) — worth telling the
// diagnoser whatever the symptom.
func (l Load) Notable() bool {
	return (l.Ratio != nil && *l.Ratio >= 1.5) || (l.RatioNow != nil && *l.RatioNow >= 1.5)
}

// KindCPUThrottling: the symptom kind whose flat-traffic text names the CPU (intake.KindCPUThrottling; not imported:
// context providers do not depend on the intake).
const KindCPUThrottling = "cpu-throttling"

// Text: the load facts for the AI (document load). cpu: the symptom is CPU throttling — only then does the
// flat-traffic text say where the CPU goes (for another symptom it would steer the model to cpu_saturation:
// db-down's availability burn did, in replay).
func (l Load) Text(ns, name string, at time.Time, cpu bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Request rate of %s/%s (platform query, read-only; times are fixed relative to the symptom start %s):\n", ns, name, at.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "  at start  %s req/s   = %s at the symptom start\n", orNoData(l.Rate), l.RateQuery)
	fmt.Fprintf(&b, "  now       %s req/s   = %s when this diagnosis runs (the busiest 1m rate of the last 3 minutes)\n", orNoData(l.RateNow), l.NowQuery)
	fmt.Fprintf(&b, "  baseline  %s req/s   = the median minute of %s – %s (%s)\n", orNoData(l.Baseline),
		l.BaselineFrom.UTC().Format("15:04"), l.BaselineTo.UTC().Format("15:04"), l.BaselineQuery)
	switch {
	case l.Ratio != nil:
		fmt.Fprintf(&b, "  ratio     ×%s at the start, ×%s now (rate / baseline)\n", num(l.Ratio), orNoData(l.RatioNow))
	case l.Rate == nil && l.Baseline == nil:
		b.WriteString("  ratio     unknown: the workload has no request metric (this is not evidence of no traffic)\n")
	default:
		b.WriteString("  ratio     unknown: no usable baseline (no data, or almost no traffic before)\n")
	}
	if l.Replicas > 0 {
		fmt.Fprintf(&b, "  replicas  %d (kube-state-metrics, desired)\n", l.Replicas)
	}
	if l.Ratio == nil {
		return b.String()
	}
	eff := *l.Ratio
	if l.RatioNow != nil {
		eff = math.Min(eff, *l.RatioNow)
	}
	switch {
	case eff >= 3:
		fmt.Fprintf(&b, "Traffic is ×%s its usual level (at the start and now). If the pods are CPU-saturated / slow, the cause is the surge of incoming traffic "+
			"(category traffic_spike, fix template set-replicas; about %d replicas for this ratio), not a too-small CPU limit.\n", num(&eff), max(l.Suggested, l.Replicas+1))
	case l.RatioNow != nil && *l.RatioNow >= 3:
		fmt.Fprintf(&b, "Traffic is ×%s its usual level now but was ×%s at the symptom start: it is rising (or arrives in bursts). "+
			"If the pods are CPU-saturated, weigh traffic_spike (set-replicas) against a CPU problem inside the pods.\n", num(l.RatioNow), num(l.Ratio))
	case *l.Ratio >= 3 && l.RatioNow != nil && *l.RatioNow < 1.5:
		b.WriteString("Traffic was far above its usual level around the symptom start but is back to normal now: the surge is over, " +
			"so whatever still saturates the pods now is not that traffic — not traffic_spike.\n")
	case eff < 0.5:
		b.WriteString("Traffic is well below its usual level: fewer requests arrive or get served (an upstream / client problem, " +
			"or this workload fails to answer) — not traffic_spike.\n")
	case eff < 1.5:
		if cpu {
			b.WriteString("Traffic is at its usual level: the CPU throttling is not caused by more requests but by something inside the " +
				"pods (work per request, a busy loop, a noisy process) — cpu_saturation, not traffic_spike.\n")
		} else {
			b.WriteString("Traffic is at its usual level: more incoming requests are not the cause of this symptom (not traffic_spike).\n")
		}
	default:
		b.WriteString("Traffic is somewhat above its usual level (between 1.5x and 3x): weigh it together with the CPU evidence.\n")
	}
	return b.String()
}

// LivenessWrong: the liveness probe fails often (≥ 15% of its runs) while the readiness probe of the same
// containers mostly succeeds (≤ 20% failed) — the process answers, the liveness probe is what is wrong. The same
// thresholds as the rule probe-liveness-wrong-path. A few liveness failures under overload (slow answers) do not count.
func (p Probes) LivenessWrong() bool {
	return p.LivenessFailed > 0 && p.LivenessFailed >= 0.15*(p.LivenessFailed+p.LivenessOK) &&
		p.ReadinessOK > 0 && p.ReadinessFailed <= 0.2*(p.ReadinessOK+p.ReadinessFailed)
}

// Text: the probe facts for the AI (document probes).
func (p Probes) Text(ns, name string, at time.Time, window time.Duration) string {
	var b strings.Builder
	when := "the symptom start"
	if p.AtDiagnosis {
		when = "the diagnosis time (eval_at; no probe had failed yet before the symptom start)"
	}
	fmt.Fprintf(&b, "Kubelet probe results of %s/%s in the %s before %s %s (%s):\n", ns, name, promDuration(window), when, at.UTC().Format(time.RFC3339), p.Query)
	if !p.Seen {
		b.WriteString("  no data (the kubelet's /metrics/probes is not scraped, or the containers have no probes)\n")
		return b.String()
	}
	cs := make([]string, 0, len(p.PerContainer))
	for c := range p.PerContainer {
		cs = append(cs, c)
	}
	sort.Strings(cs)
	for _, c := range cs {
		m := p.PerContainer[c]
		fmt.Fprintf(&b, "  container %s: liveness failed %s / successful %s; readiness failed %s / successful %s\n", c,
			cnt(m["Liveness/failed"]), cnt(m["Liveness/successful"]), cnt(m["Readiness/failed"]), cnt(m["Readiness/successful"]))
	}
	if p.LivenessWrong() {
		b.WriteString("The liveness probe fails while the readiness probe of the same containers succeeds: the process answers, so the liveness " +
			"probe itself is wrong (path / port / timing) — compare liveness and readiness in workload_spec (category probe_misconfiguration).\n")
	}
	return b.String()
}

func cnt(v float64) string { return strconv.FormatFloat(math.Round(v), 'f', -1, 64) }

func num(v *float64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatFloat(round3(*v), 'g', -1, 64)
}

func orNoData(v *float64) string {
	if v == nil {
		return "no data"
	}
	return num(v)
}

func intOrEmpty(n int) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}

func round3(v float64) float64 {
	if v == 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return v
	}
	s, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 3, 64), 64)
	return s
}
