// Package activity: a port.ContextProvider that tells the diagnoser what the target workload's own WORK is doing
// when its pods look healthy: is it serving fewer requests than usual, are more of them failing, is its own error /
// timeout counter climbing, is its queue backlog growing, did the thing it processes stop. The fault zoo's
// "pods healthy, orders do not move" scenario (a worker whose every transaction times out) went undiagnosed because the
// model checked restarts, OOM, CPU and memory and never saw the worker's own failures.
//
// Generic: no application is known. Metrics are found by convention, per target, with one discovery query:
//
//	request families (first name present for the target in each family's list; at most MaxFamilies families)
//	  span   traces_span_metrics_calls_total (OTel collector spanmetrics; SERVER / CONSUMER spans; error = status_code ERROR)
//	  http   http_server_request_duration_seconds_count, http_server_requests_seconds_count, http_requests_total …
//	         (failed = a 5xx / error status in whichever status label the family uses)
//	  rpc    rpc_server_duration_milliseconds_count …, grpc_server_handled_total (failed = a non-OK status code)
//	counters by name pattern (DefaultErrors / DefaultThroughput: *_errors_total, *_failures_total, *_timeouts_total …
//	  and *_processed_total, *_handled_total …; infrastructure counters excluded)
//	backlog gauges by name pattern (DefaultLag: *_lag, *_backlog, *_queue_depth …)
//
// The target's identity across those metrics is a derived "workload" label: the Deployment / StatefulSet / Job name
// from the pod label, else service_name, service, consumergroup / consumer_group, else the last segment of job. Every
// query is a read-only instant query at a fixed time (the evaluation time, contract.AnnotationEvalAt, or a fixed
// offset before the symptom start), so a replay over a TSDB copy gets the same answer as live:
//
//	now     sum by (workload, namespace, st) (rate(<metric>[2m]))                        at eval   (st = the unified status)
//	usual   quantile_over_time(0.5, (<the same, 5m rate>)[1h:1m])                         at start − gap   (median minute of the usual hour)
//	backlog sum by (workload, namespace) (<gauge>)                                        at eval and at start − gap
//
// Abnormal = (each only with enough volume): the failed share of requests ≥ 5 points and 2x above its usual level; the
// request or processed rate ≤ 20% of its usual level (usual ≥ 0.05/s); an error counter rising ≥ 3 events in the now
// window and above 2x its usual rate; a backlog ≥ 50 and ≥ 2x what it was before. Nothing abnormal → no document (an
// irrelevant document is not free: facts unrelated to the symptom steered the models off course); the labels are
// always set so rules can read them ("" = no metric found for the target).
//
// Intake vs processing (optional, declared per application in the config as Provider.Intake pairs): a consumer whose
// work arrives faster than it completes it shows no abnormal counter of its own (the processed rate is even normal or
// higher). For a pair {inflow counter, outflow counter, optional extra matchers on the inflow series} the provider reads
// the namespace-wide inflow rate and the target's own outflow rate; only when the target has the outflow counter, the
// inflow is at least IntakeRatio times the outflow and IntakeRise times its own usual level (and at least MinIntake/s)
// does the document get one extra line starting with IntakeMarker. Otherwise nothing is added: no pair configured,
// a metric missing, a query failing, intake not elevated, or intake within reach of processing leave the document, the
// labels and the queries of the other facts exactly as they were.
//
// Output is at most MaxLines lines of metric name + numbers (no label values, so nothing to redact beyond the validated
// metric names), annotation AnnotationWork (document workload_activity).
package activity

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/siblings"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// Annotation: the abnormal work facts as text (document workload_activity).
const Annotation = "remedy.activity"

// Target labels. "" = no metric of that kind found for the target; "none" = looked, nothing abnormal.
const (
	LabelSeen    = "remedy_work_seen"    // "1" when any request family / counter / gauge exists for the target
	LabelFailing = "remedy_work_failing" // families / counters whose failures rose, "+"-joined (max MaxLabelItems)
	LabelStalled = "remedy_work_stalled" // families / counters whose rate collapsed
	LabelLagging = "remedy_work_lagging" // backlog gauges that grew
)

// IntakeMarker starts the line that compares the intake rate with the processing rate (document workload_activity).
const IntakeMarker = "Intake vs processing:"

// Defaults and bounds.
const (
	// DefaultErrors / DefaultThroughput / DefaultLag: metric names (regular expressions over __name__, anchored).
	DefaultErrors     = `.+_(errors?|failures?|failed|exceptions?|panics?|timeouts?|timed_out|rejected|dropped|aborted)_total|.+_timeouts?_.+_total`
	DefaultThroughput = siblings.DefaultThroughput
	DefaultLag        = `.+_(lag|lag_messages|lag_seconds|lag_ratio|backlog|queue_depth|queue_length|queue_size)`
	DefaultExclude    = siblings.DefaultExclude
	NowWindow         = 2 * time.Minute
	DefaultBaseline   = time.Hour
	DefaultGap        = 15 * time.Minute
	MaxFamilies       = 3
	DefaultMaxMetrics = 8
	MaxLines          = 8
	MaxLabelItems     = 5
	MinRate           = 0.05 // per second: below this "usual" means idle
	StallRatio        = 0.2
	IntakeRatio       = 1.5 // intake must exceed processing by this factor
	IntakeRise        = 2.0 // ... and its own usual level by this factor
	MinIntake         = 0.5 // per second
	MaxIntakePairs    = 3
	MinEvents         = 3.0  // failed requests / counter increments in the now window before a rise counts
	RatioRise         = 0.05 // failed share must exceed its usual level by this much (and 2x)
	LagMin            = 50.0
	// MaxQueryLen: the prometheus source refuses longer expressions (DefaultMaxQueryLen is 4096).
	MaxQueryLen = 4000
)

// Vectorer: instant vector queries with labels (prometheus.Source).
type Vectorer interface {
	Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error)
}

// Provider: see the package doc. Zero values mean the defaults.
type Provider struct {
	Src        Vectorer
	Errors     string // regex over __name__ (counters of failures)
	Throughput string // regex over __name__ (counters of work done)
	Lag        string // regex over __name__ (backlog gauges)
	Exclude    string // regex over __name__ (default DefaultExclude)
	Baseline   time.Duration
	Gap        time.Duration
	MaxMetrics int
	// Intake: declared inflow / outflow counter pairs (see the package doc); nil = no such fact.
	Intake []IntakePair
}

// IntakePair: the counter of work arriving, the counter of work completed, and optional extra label matchers
// (e.g. `app="x"`, comma-separated) that narrow the inflow series. The outflow is always the target's own series.
type IntakePair struct {
	Inflow, Outflow, Select string
}

var selectRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(=|!=|=~|!~)"[^"\\{}]*"(,[a-zA-Z_][a-zA-Z0-9_]*(=|!=|=~|!~)"[^"\\{}]*")*$`)

// Valid reports whether the pair can be put into a query.
func (ip IntakePair) Valid() error {
	if !metricRe.MatchString(ip.Inflow) || !metricRe.MatchString(ip.Outflow) {
		return fmt.Errorf("intake: inflow and outflow must be metric names")
	}
	if ip.Select != "" && !selectRe.MatchString(ip.Select) {
		return fmt.Errorf("intake: select %q is not a list of label matchers", ip.Select)
	}
	return nil
}

var dnsRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

var metricRe = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]{0,200}$`)

func or[T comparable](v, d T) T {
	var zero T
	if v == zero {
		return d
	}
	return v
}

// Family: a way applications expose "requests, and which of them failed". Metrics are alternatives (the first one
// present for the target is used); Status lists the label names that may carry the outcome, unified into "st".
type Family struct {
	Name    string
	Metrics []string
	Select  string // extra matchers on the series
	Status  []string
	Failed  func(st string) bool
}

func failedHTTP(st string) bool {
	switch strings.ToLower(st) {
	case "error", "failure", "failed", "fail":
		return true
	}
	return strings.HasPrefix(st, "5")
}

func failedRPC(st string) bool {
	return st != "" && st != "0" && !strings.EqualFold(st, "ok")
}

// Families: the request families, in priority order.
var Families = []Family{
	{Name: "span", Metrics: []string{"traces_span_metrics_calls_total", "traces_spanmetrics_calls_total", "calls_total"},
		Select: `span_kind=~"SPAN_KIND_SERVER|SPAN_KIND_CONSUMER"`, Status: []string{"status_code"},
		Failed: func(st string) bool { return st == "STATUS_CODE_ERROR" }},
	{Name: "http", Metrics: []string{"http_server_request_duration_seconds_count", "http_server_duration_milliseconds_count",
		"http_server_requests_seconds_count", "http_server_requests_total", "http_requests_total", "http_request_duration_seconds_count"},
		Status: []string{"http_response_status_code", "http_status_code", "status_code", "status", "code", "response_code"}, Failed: failedHTTP},
	{Name: "rpc", Metrics: []string{"rpc_server_duration_milliseconds_count", "rpc_server_duration_seconds_count",
		"rpc_server_call_duration_seconds_count", "grpc_server_handled_total"},
		Status: []string{"rpc_grpc_status_code", "rpc_response_status_code", "grpc_code"}, Failed: failedRPC},
}

// workloadOf wraps an instant-vector expression so every series carries "workload" (and "namespace" when only
// k8s_namespace_name exists). Later label_replace calls win: the pod-derived name is the most specific.
func workloadOf(inner string) string {
	e := fmt.Sprintf(`label_replace(%s, "namespace", "$1", "k8s_namespace_name", "(.+)")`, inner)
	for _, l := range []string{"job", "consumergroup", "consumer_group", "service", "service_name"} {
		re := "(.+)"
		if l == "job" {
			re = "(?:.*/)?(.+)"
		}
		e = fmt.Sprintf(`label_replace(%s, "workload", "$1", %q, %q)`, e, l, re)
	}
	e = fmt.Sprintf(`label_replace(%s, "workload", "$1", "pod", "^(.+)-[0-9]+$")`, e)
	return fmt.Sprintf(`label_replace(%s, "workload", "$1", "pod", "^(.+?)(?:-[bcdfghjklmnpqrstvwxz2456789]{6,10})?-[bcdfghjklmnpqrstvwxz2456789]{5}$")`, e)
}

// ofTarget: keep only the target's series.
func ofTarget(inner, name string) string {
	return fmt.Sprintf(`%s and on (workload) label_replace(vector(1), "workload", %q, "", "")`, workloadOf(inner), name)
}

// statusOf unifies the outcome labels of a family into "st" (the first label present wins: later replaces are listed
// first-to-last in reverse).
func statusOf(inner string, labels []string) string {
	e := inner
	for i := len(labels) - 1; i >= 0; i-- {
		e = fmt.Sprintf(`label_replace(%s, "st", "$1", %q, "(.+)")`, e, labels[i])
	}
	return e
}

// Queries: the queries of one family / counter for a target (exported for tests and docs). agg = the label set kept.
func requestQueries(ns, name string, f Family, metric string, baseline time.Duration) (now, usual string) {
	sel := fmt.Sprintf(`__name__=%q`, metric)
	if f.Select != "" {
		sel += "," + f.Select
	}
	by := "workload, namespace, st"
	mk := func(w string) string {
		inner := fmt.Sprintf(`rate({%s}[%s])`, sel, w)
		return fmt.Sprintf(`sum by (%s) (%s)`, by, ofTarget(statusOf(inner, f.Status), name))
	}
	now = mk(promDuration(NowWindow))
	usual = fmt.Sprintf(`quantile_over_time(0.5, (%s)[%s:1m])`, mk("5m"), promDuration(baseline))
	return now, usual
}

func counterQueries(name, metric string, baseline time.Duration) (now, usual string) {
	mk := func(w string) string {
		return fmt.Sprintf(`sum by (workload, namespace) (%s)`, ofTarget(fmt.Sprintf(`rate(%s[%s])`, metric, w), name))
	}
	return mk(promDuration(NowWindow)), fmt.Sprintf(`quantile_over_time(0.5, (%s)[%s:1m])`, mk("5m"), promDuration(baseline))
}

func gaugeQuery(name, metric string) string {
	return fmt.Sprintf(`sum by (workload, namespace) (%s)`, ofTarget(metric, name))
}

func promDuration(d time.Duration) string {
	if d%time.Hour == 0 {
		return strconv.Itoa(int(d/time.Hour)) + "h"
	}
	return strconv.Itoa(int(math.Ceil(d.Minutes()))) + "m"
}

// Finding kinds.
const (
	KindFailing = "failing"
	KindStalled = "stalled"
	KindLagging = "lagging"
)

// Finding: one abnormal fact.
type Finding struct {
	Kind   string
	Family string // request family name; "" for counters / gauges
	Metric string
	// failing (requests): Now / Usual = failed share (0..1), Rate = failed requests per second now.
	// failing (counter): Now / Usual = events per second.
	// stalled: Now / Usual = per second.   lagging: Now / Usual = backlog now / before.
	Now, Usual, Rate float64
	Before           time.Time
}

// Intake: one pair whose intake exceeds its processing, per second now; Usual = the usual intake.
type Intake struct {
	Inflow, Outflow        string
	InRate, OutRate, Usual float64
}

// Facts: what the provider found for one symptom.
type Facts struct {
	At       time.Time
	Seen     bool
	Seens    int // families + counters + gauges found
	Findings []Finding
	// Context: the request rate of the first family with data, shown beside the findings.
	Context        *Finding
	From, To       time.Time // the usual window
	Truncated      bool
	Intakes        []Intake
	FamiliesUsed   []string
	CountersUsed   []string
	BacklogsUsed   []string
	UsualQueryLens int // longest query (for tests)
}

// Enrich implements port.ContextProvider. Only workload targets are looked at.
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	ns, name := s.Target.Namespace, s.Target.Name
	if ns == "" || name == "" || !dnsRe.MatchString(ns) || !dnsRe.MatchString(name) || s.StartsAt.IsZero() {
		return nil
	}
	f, err := p.Facts(ctx, ns, name, s.StartsAt, contract.EvalAt(*s))
	if err != nil {
		return fmt.Errorf("activity: %w", err)
	}
	labels := make(map[string]string, len(s.Target.Labels)+4)
	for k, v := range s.Target.Labels {
		labels[k] = v
	}
	labels[LabelSeen], labels[LabelFailing], labels[LabelStalled], labels[LabelLagging] = "", "", "", ""
	if f.Seen {
		labels[LabelSeen] = "1"
		labels[LabelFailing], labels[LabelStalled], labels[LabelLagging] = f.list(KindFailing), f.list(KindStalled), f.list(KindLagging)
	}
	s.Target.Labels = labels
	ann := make(map[string]string, len(s.Annotations)+1)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	delete(ann, Annotation)
	if len(f.Findings) > 0 || len(f.Intakes) > 0 {
		ann[Annotation] = f.Text(ns, name)
	}
	s.Annotations = ann
	return nil
}

func (f Facts) list(kind string) string {
	seen := map[string]bool{}
	var out []string
	for _, x := range f.Findings {
		n := x.Metric
		if x.Family != "" {
			n = x.Family
		}
		if x.Kind == kind && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return "none"
	}
	sort.Strings(out)
	if len(out) > MaxLabelItems {
		out = out[:MaxLabelItems]
	}
	return strings.Join(out, "+")
}

// Facts runs the queries. eval zero = the start.
func (p *Provider) Facts(ctx context.Context, ns, name string, start, eval time.Time) (Facts, error) {
	if eval.IsZero() || eval.Before(start) {
		eval = start
	}
	errRe, tpRe, lagRe := or(p.Errors, DefaultErrors), or(p.Throughput, DefaultThroughput), or(p.Lag, DefaultLag)
	ex := or(p.Exclude, DefaultExclude)
	cErr, cTp, cLag, err := compile3(errRe, tpRe, lagRe, ex)
	if err != nil {
		return Facts{}, err
	}
	gap, baseline := or(p.Gap, DefaultGap), or(p.Baseline, DefaultBaseline)
	before := start.Add(-gap)
	out := Facts{At: eval, To: before, From: before.Add(-baseline)}

	var famNames []string
	for _, f := range Families {
		famNames = append(famNames, f.Metrics...)
	}
	// The exclusion pattern applies to pattern-found names only (below): a family metric is never filtered by it.
	all := append([]string{}, famNames...)
	all = append(all, "("+errRe+")", "("+tpRe+")", "("+lagRe+")")
	pairs := p.validPairs()
	for _, ip := range pairs {
		all = append(all, ip.Outflow)
	}
	q := fmt.Sprintf(`group by (__name__) (%s)`, ofTarget(fmt.Sprintf(`{__name__=~%q}`, strings.Join(all, "|")), name))
	out.UsualQueryLens = len(q)
	found, err := p.Src.Vector(ctx, q, eval)
	if err != nil {
		return out, err
	}
	have := map[string]bool{}
	var extra []string
	for _, s := range found {
		n := s.Labels["__name__"]
		if !metricRe.MatchString(n) {
			continue
		}
		have[n] = true
	}
	isFam := map[string]bool{}
	for _, n := range famNames {
		isFam[n] = true
	}
	for n := range have {
		if !isFam[n] && !excluded(n, ex) {
			extra = append(extra, n)
		}
	}
	sort.Strings(extra)

	// request families: the first metric of each family that exists for the target
	used := 0
	for _, fam := range Families {
		if used >= MaxFamilies {
			break
		}
		metric := ""
		for _, m := range fam.Metrics {
			if have[m] {
				metric = m
				break
			}
		}
		if metric == "" {
			continue
		}
		used++
		out.Seen = true
		out.FamiliesUsed = append(out.FamiliesUsed, fam.Name)
		qn, qu := requestQueries(ns, name, fam, metric, baseline)
		out.UsualQueryLens = maxInt(out.UsualQueryLens, len(qn), len(qu))
		now, err := p.byStatus(ctx, qn, eval, ns)
		if err != nil {
			return out, err
		}
		usual, err := p.byStatus(ctx, qu, before, ns)
		if err != nil {
			return out, err
		}
		fs := requestFindings(fam, metric, now, usual)
		out.Findings = append(out.Findings, fs...)
		if out.Context == nil {
			tn, tu := total(now), total(usual)
			out.Context = &Finding{Kind: "context", Family: fam.Name, Metric: metric, Now: tn, Usual: tu}
		}
	}

	limit := or(p.MaxMetrics, DefaultMaxMetrics)
	nctr, nlag := 0, 0
	for _, m := range extra {
		switch {
		case cErr.MatchString(m) || cTp.MatchString(m):
			if nctr >= limit {
				out.Truncated = true
				continue
			}
			nctr++
			out.Seen = true
			out.CountersUsed = append(out.CountersUsed, m)
			qn, qu := counterQueries(name, m, baseline)
			out.UsualQueryLens = maxInt(out.UsualQueryLens, len(qn), len(qu))
			now, err := p.byKey(ctx, qn, eval, ns)
			if err != nil {
				return out, err
			}
			usual, err := p.byKey(ctx, qu, before, ns)
			if err != nil {
				return out, err
			}
			n, u := now, usual
			switch {
			case cErr.MatchString(m) && n*NowWindow.Seconds() >= MinEvents && n > 2*u:
				out.Findings = append(out.Findings, Finding{Kind: KindFailing, Metric: m, Now: n, Usual: u})
			case cTp.MatchString(m) && !cErr.MatchString(m) && u >= MinRate && n <= StallRatio*u:
				out.Findings = append(out.Findings, Finding{Kind: KindStalled, Metric: m, Now: n, Usual: u})
			}
		case cLag.MatchString(m):
			if nlag >= limit {
				out.Truncated = true
				continue
			}
			nlag++
			out.Seen = true
			out.BacklogsUsed = append(out.BacklogsUsed, m)
			g := gaugeQuery(name, m)
			now, err := p.byKey(ctx, g, eval, ns)
			if err != nil {
				return out, err
			}
			was, err := p.byKey(ctx, g, before, ns)
			if err != nil {
				return out, err
			}
			if now >= LagMin && now >= 2*math.Max(was, 1) {
				out.Findings = append(out.Findings, Finding{Kind: KindLagging, Metric: m, Now: now, Usual: was, Before: before})
			}
		}
	}
	for _, ip := range pairs {
		// best effort: a missing metric or a failing query only means no intake fact
		if have[ip.Outflow] {
			if in, ok := p.intake(ctx, ns, name, ip, eval, before, baseline); ok {
				out.Intakes = append(out.Intakes, in)
			}
		}
	}
	sort.SliceStable(out.Findings, func(i, j int) bool {
		a, b := out.Findings[i], out.Findings[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Metric < b.Metric
	})
	return out, nil
}

func (p *Provider) validPairs() []IntakePair {
	var out []IntakePair
	for _, ip := range p.Intake {
		if ip.Valid() == nil && len(out) < MaxIntakePairs {
			out = append(out, ip)
		}
	}
	return out
}

func inflowQuery(ns string, ip IntakePair, window string) string {
	sel := fmt.Sprintf(`namespace=%q`, ns)
	if ip.Select != "" {
		sel += "," + ip.Select
	}
	return fmt.Sprintf(`sum(rate(%s{%s}[%s]))`, ip.Inflow, sel, window)
}

// intake: ok only when the target's processing is clearly behind an elevated intake.
func (p *Provider) intake(ctx context.Context, ns, name string, ip IntakePair, eval, before time.Time, baseline time.Duration) (Intake, bool) {
	in, ok := p.scalar(ctx, inflowQuery(ns, ip, promDuration(NowWindow)), eval)
	if !ok || in < MinIntake {
		return Intake{}, false
	}
	qn, _ := counterQueries(name, ip.Outflow, baseline)
	out, err := p.byKey(ctx, qn, eval, ns)
	if err != nil || in < IntakeRatio*out {
		return Intake{}, false
	}
	usual, ok := p.scalar(ctx, fmt.Sprintf(`quantile_over_time(0.5, (%s)[%s:1m])`, inflowQuery(ns, ip, "5m"), promDuration(baseline)), before)
	if !ok || in < IntakeRise*usual {
		return Intake{}, false
	}
	return Intake{Inflow: ip.Inflow, Outflow: ip.Outflow, InRate: in, OutRate: out, Usual: usual}, true
}

// scalar: the value of a single-sample instant query; ok = false when it failed or returned nothing usable.
func (p *Provider) scalar(ctx context.Context, q string, at time.Time) (float64, bool) {
	ss, err := p.Src.Vector(ctx, q, at)
	if err != nil || len(ss) == 0 || bad(ss[0].Value) {
		return 0, false
	}
	return ss[0].Value, true
}

func compile3(a, b, c, ex string) (ra, rb, rc *regexp.Regexp, err error) {
	for i, p := range []string{a, b, c, ex} {
		if _, e := regexp.Compile(p); e != nil {
			return nil, nil, nil, fmt.Errorf("pattern %d: %w", i+1, e)
		}
	}
	ra = regexp.MustCompile("^(?:" + a + ")$")
	rb = regexp.MustCompile("^(?:" + b + ")$")
	rc = regexp.MustCompile("^(?:" + c + ")$")
	return ra, rb, rc, nil
}

// excluded: the exclusion pattern is a prefix pattern over names (siblings.DefaultExclude style).
func excluded(name, ex string) bool {
	re, err := regexp.Compile("^(?:" + ex + ")$")
	return err == nil && re.MatchString(name)
}

func maxInt(a int, rest ...int) int {
	for _, r := range rest {
		if r > a {
			a = r
		}
	}
	return a
}

type statusRow struct {
	st string
	v  float64
}

func (p *Provider) byStatus(ctx context.Context, q string, at time.Time, ns string) ([]statusRow, error) {
	ss, err := p.Src.Vector(ctx, q, at)
	if err != nil {
		return nil, err
	}
	var out []statusRow
	for _, s := range ss {
		if bad(s.Value) || (s.Labels["namespace"] != "" && s.Labels["namespace"] != ns) {
			continue
		}
		out = append(out, statusRow{s.Labels["st"], s.Value})
	}
	return out, nil
}

func (p *Provider) byKey(ctx context.Context, q string, at time.Time, ns string) (float64, error) {
	ss, err := p.Src.Vector(ctx, q, at)
	if err != nil {
		return 0, err
	}
	var v float64
	for _, s := range ss {
		if bad(s.Value) || (s.Labels["namespace"] != "" && s.Labels["namespace"] != ns) {
			continue
		}
		v += s.Value
	}
	return v, nil
}

func bad(v float64) bool { return math.IsNaN(v) || math.IsInf(v, 0) }

func total(rows []statusRow) float64 {
	var t float64
	for _, r := range rows {
		t += r.v
	}
	return t
}

func failed(rows []statusRow, f Family) float64 {
	var t float64
	for _, r := range rows {
		if f.Failed(r.st) {
			t += r.v
		}
	}
	return t
}

func requestFindings(f Family, metric string, now, usual []statusRow) []Finding {
	var out []Finding
	tn, tu := total(now), total(usual)
	fn, fu := failed(now, f), failed(usual, f)
	var rn, ru float64
	if tn > 0 {
		rn = fn / tn
	}
	if tu > 0 {
		ru = fu / tu
	}
	if fn*NowWindow.Seconds() >= MinEvents && rn >= ru+RatioRise && rn >= 2*ru {
		out = append(out, Finding{Kind: KindFailing, Family: f.Name, Metric: metric, Now: rn, Usual: ru, Rate: fn})
	}
	if tu >= MinRate && tn <= StallRatio*tu {
		out = append(out, Finding{Kind: KindStalled, Family: f.Name, Metric: metric, Now: tn, Usual: tu})
	}
	return out
}

// Text: the document for the AI. At most MaxLines lines.
func (f Facts) Text(ns, name string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Work done by %s/%s itself (platform queries, read-only, at the diagnosis time %s; \"now\" = the last %s, "+
		"\"usual\" = the median minute of %s–%s):\n", ns, name, f.At.UTC().Format(time.RFC3339), promDuration(NowWindow),
		f.From.UTC().Format("15:04"), f.To.UTC().Format("15:04"))
	lines := 0
	for _, x := range f.Findings {
		if lines >= MaxLines {
			fmt.Fprintf(&b, "  … +%d more\n", len(f.Findings)-lines)
			break
		}
		lines++
		switch {
		case x.Kind == KindFailing && x.Family != "":
			fmt.Fprintf(&b, "  requests [%s: %s]: %s of them fail now (usual %s), %s failed/s\n", x.Family, x.Metric, pct(x.Now), pct(x.Usual), num(x.Rate))
		case x.Kind == KindFailing:
			fmt.Fprintf(&b, "  counter %s: %s/s now, usual %s/s\n", x.Metric, num(x.Now), num(x.Usual))
		case x.Kind == KindStalled && x.Family != "":
			fmt.Fprintf(&b, "  requests [%s: %s]: %s/s now, usual %s/s\n", x.Family, x.Metric, num(x.Now), num(x.Usual))
		case x.Kind == KindStalled:
			fmt.Fprintf(&b, "  counter %s: %s/s now, usual %s/s (work done)\n", x.Metric, num(x.Now), num(x.Usual))
		case x.Kind == KindLagging:
			fmt.Fprintf(&b, "  backlog %s: %s now, %s at %s\n", x.Metric, num(x.Now), num(x.Usual), x.Before.UTC().Format("15:04"))
		}
	}
	for _, x := range f.Intakes {
		mult := x.InRate / math.Max(x.Usual, MinRate)
		fmt.Fprintf(&b, "%s intake %s/s (%s) > processing %s/s (%s); usual intake %s/s, now %sx that. Work arrives faster than this workload completes it, so the backlog grows by about %s/s.\n",
			IntakeMarker, num(x.InRate), x.Inflow, num(x.OutRate), x.Outflow, num(x.Usual), num(math.Round(mult*10)/10), num(x.InRate-x.OutRate))
	}
	if c := f.Context; c != nil && !hasFamily(f.Findings, c.Family) {
		fmt.Fprintf(&b, "  (requests [%s: %s]: %s/s now, usual %s/s)\n", c.Family, c.Metric, num(c.Now), num(c.Usual))
	}
	b.WriteString("Facts about this workload's own work, not a verdict: the pods can be healthy while the work fails or does not move. " +
		"The metric names come from the application; only their movement is evidence. Check the cause with your own queries (claims must be queries).\n")
	return b.String()
}

func hasFamily(fs []Finding, fam string) bool {
	for _, x := range fs {
		if x.Family == fam {
			return true
		}
	}
	return false
}

func pct(r float64) string { return strconv.FormatFloat(math.Round(r*1000)/10, 'f', -1, 64) + "%" }

func num(v float64) string {
	if v == 0 {
		return "0"
	}
	return strconv.FormatFloat(math.Round(v*1000)/1000, 'g', -1, 64)
}
