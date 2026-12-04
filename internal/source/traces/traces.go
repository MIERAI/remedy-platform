// Package traces: distributed traces as evidence (design §6.21) — read-only Jaeger / Tempo HTTP APIs. Off unless
// the environment configures `traces:`.
//
// Expressions (source "traces", numeric results, verified like PromQL claims by running them again):
//
//	traces:<service>:p50|p95|p99|error_ratio|calls          the service's own spans
//	traces:<caller>-><callee>:p50|p95|p99|error_ratio|calls  one hop: a callee span whose parent span is the caller's
//
// Latencies are seconds. Only span service names, durations, parent links and error status are read; span
// attributes are untrusted data and never interpreted beyond the error flag.
package traces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// SourceName: the source the AI queries.
const SourceName = "traces"

// Span: what this package reads of a span.
type Span struct {
	ID, Parent string
	Service    string
	Duration   time.Duration
	Error      bool
}

// Trace: the spans of one trace.
type Trace []Span

// Backend: read-only trace search.
type Backend interface {
	// Find: up to limit traces with a span of service in [start, end].
	Find(ctx context.Context, service string, start, end time.Time, limit int) ([]Trace, error)
}

// Source implements port.Source over a backend.
type Source struct {
	B      Backend
	Window time.Duration // default 5m: traces this long before the evaluation time
	Limit  int           // default 200
	Now    func() time.Time
}

func (s *Source) Name() string { return SourceName }

var (
	svcRe  = `[a-z0-9][a-z0-9._-]{0,62}`
	exprRe = regexp.MustCompile(`^traces:(` + svcRe + `)(?:->(` + svcRe + `))?:(p50|p95|p99|error_ratio|calls)$`)
)

// Expr: a parsed expression.
type Expr struct {
	Service, Callee, Stat string // Callee "" = the service's own spans
}

// Parse an expression.
func Parse(e string) (Expr, error) {
	m := exprRe.FindStringSubmatch(strings.TrimSpace(e))
	if m == nil {
		return Expr{}, fmt.Errorf("traces: %q is not traces:<service>[-><callee>]:p50|p95|p99|error_ratio|calls", e)
	}
	return Expr{Service: m[1], Callee: m[2], Stat: m[3]}, nil
}

// Query implements port.Source.
func (s *Source) Query(ctx context.Context, q port.Query) (port.Result, error) {
	x, err := Parse(q.Expr)
	if err != nil {
		return port.Result{}, err
	}
	end := q.At
	if end.IsZero() {
		end = time.Now()
		if s.Now != nil {
			end = s.Now()
		}
	}
	w, limit := s.Window, s.Limit
	if w <= 0 {
		w = 5 * time.Minute
	}
	if limit <= 0 {
		limit = 200
	}
	ts, err := s.B.Find(ctx, x.Service, end.Add(-w), end, limit)
	if err != nil {
		return port.Result{}, err
	}
	v, n := Stat(ts, x)
	if n == 0 {
		return port.Result{Text: "no spans"}, nil // no data: not a value (like an empty PromQL result)
	}
	return port.Result{Value: &v, Series: n}, nil
}

// Stat: the expression's value over the traces and the number of spans it used.
func Stat(ts []Trace, x Expr) (float64, int) {
	var durs []float64
	errs := 0
	for _, t := range ts {
		byID := map[string]Span{}
		for _, sp := range t {
			byID[sp.ID] = sp
		}
		for _, sp := range t {
			switch {
			case x.Callee == "" && sp.Service == x.Service:
				// the service's own spans: entry spans only (the parent is another service or none), so one request
				// counts once
				if p, ok := byID[sp.Parent]; ok && p.Service == x.Service {
					continue
				}
			case x.Callee != "" && sp.Service == x.Callee:
				if p, ok := byID[sp.Parent]; !ok || p.Service != x.Service {
					continue
				}
			default:
				continue
			}
			durs = append(durs, sp.Duration.Seconds())
			if sp.Error {
				errs++
			}
		}
	}
	n := len(durs)
	if n == 0 {
		return 0, 0
	}
	switch x.Stat {
	case "calls":
		return float64(n), n
	case "error_ratio":
		return float64(errs) / float64(n), n
	}
	sort.Float64s(durs)
	p := map[string]float64{"p50": 0.5, "p95": 0.95, "p99": 0.99}[x.Stat]
	i := int(math.Ceil(p*float64(n))) - 1
	return durs[max(i, 0)], n
}

// ---------------------------------------------------------------- backends

// maxBody: the most bytes read of one response.
const maxBody = 32 << 20

func get(ctx context.Context, c *http.Client, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("GET %s: %s: %s", redactURL(u), resp.Status, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(out)
}

func redactURL(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return "(url)"
	}
	p.User, p.RawQuery = nil, ""
	return p.String()
}

// Jaeger: the Jaeger query HTTP API (GET /api/traces).
type Jaeger struct {
	URL    string
	Client *http.Client
}

func (j *Jaeger) Find(ctx context.Context, service string, start, end time.Time, limit int) ([]Trace, error) {
	v := url.Values{"service": {service}, "start": {strconv.FormatInt(start.UnixMicro(), 10)},
		"end": {strconv.FormatInt(end.UnixMicro(), 10)}, "limit": {strconv.Itoa(limit)}}
	var r struct {
		Data []struct {
			Spans []struct {
				SpanID     string `json:"spanID"`
				ProcessID  string `json:"processID"`
				Duration   int64  `json:"duration"` // µs
				References []struct {
					RefType string `json:"refType"`
					SpanID  string `json:"spanID"`
				} `json:"references"`
				Tags []struct {
					Key   string `json:"key"`
					Value any    `json:"value"`
				} `json:"tags"`
			} `json:"spans"`
			Processes map[string]struct {
				ServiceName string `json:"serviceName"`
			} `json:"processes"`
		} `json:"data"`
	}
	if err := get(ctx, client(j.Client), strings.TrimRight(j.URL, "/")+"/api/traces?"+v.Encode(), &r); err != nil {
		return nil, err
	}
	var out []Trace
	for _, d := range r.Data {
		var t Trace
		for _, sp := range d.Spans {
			s := Span{ID: sp.SpanID, Service: d.Processes[sp.ProcessID].ServiceName, Duration: time.Duration(sp.Duration) * time.Microsecond}
			for _, ref := range sp.References {
				if ref.RefType == "CHILD_OF" {
					s.Parent = ref.SpanID
				}
			}
			for _, tag := range sp.Tags {
				s.Error = s.Error || isError(tag.Key, tag.Value)
			}
			t = append(t, s)
		}
		out = append(out, t)
	}
	return out, nil
}

// isError: the error flags tracers set.
func isError(k string, v any) bool {
	s := strings.ToLower(fmt.Sprint(v))
	switch k {
	case "error":
		return s == "true"
	case "otel.status_code":
		return s == "error"
	case "http.status_code", "http.response.status_code":
		n, _ := strconv.Atoi(s)
		return n >= 500
	}
	return false
}

// Tempo: the Tempo HTTP API (GET /api/search, then GET /api/traces/<id> in OTLP JSON).
type Tempo struct {
	URL    string
	Client *http.Client
}

func (tp *Tempo) Find(ctx context.Context, service string, start, end time.Time, limit int) ([]Trace, error) {
	base := strings.TrimRight(tp.URL, "/")
	v := url.Values{"tags": {"service.name=" + service}, "start": {strconv.FormatInt(start.Unix(), 10)},
		"end": {strconv.FormatInt(end.Unix(), 10)}, "limit": {strconv.Itoa(limit)}}
	var sr struct {
		Traces []struct {
			TraceID string `json:"traceID"`
		} `json:"traces"`
	}
	c := client(tp.Client)
	if err := get(ctx, c, base+"/api/search?"+v.Encode(), &sr); err != nil {
		return nil, err
	}
	var out []Trace
	var errs []error
	for i, t := range sr.Traces {
		if i >= limit {
			break
		}
		if !hexRe.MatchString(t.TraceID) {
			continue
		}
		var tr otlp
		if err := get(ctx, c, base+"/api/traces/"+t.TraceID, &tr); err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, tr.spans())
	}
	if len(out) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

var hexRe = regexp.MustCompile(`^[0-9a-fA-F]{1,32}$`)

// otlp: the OTLP JSON trace (Tempo answers with "batches" or "resourceSpans").
type otlp struct {
	Batches       []resourceSpans `json:"batches"`
	ResourceSpans []resourceSpans `json:"resourceSpans"`
}

type resourceSpans struct {
	Resource struct {
		Attributes []kv `json:"attributes"`
	} `json:"resource"`
	ScopeSpans []struct {
		Spans []struct {
			SpanID       string `json:"spanId"`
			ParentSpanID string `json:"parentSpanId"`
			Start        string `json:"startTimeUnixNano"`
			End          string `json:"endTimeUnixNano"`
			Status       struct {
				Code any `json:"code"`
			} `json:"status"`
			Attributes []kv `json:"attributes"`
		} `json:"spans"`
	} `json:"scopeSpans"`
}

type kv struct {
	Key   string `json:"key"`
	Value struct {
		StringValue string `json:"stringValue"`
		IntValue    any    `json:"intValue"`
	} `json:"value"`
}

func (o otlp) spans() Trace {
	var t Trace
	for _, rs := range append(o.Batches, o.ResourceSpans...) {
		svc := ""
		for _, a := range rs.Resource.Attributes {
			if a.Key == "service.name" {
				svc = a.Value.StringValue
			}
		}
		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				st, _ := strconv.ParseInt(sp.Start, 10, 64)
				en, _ := strconv.ParseInt(sp.End, 10, 64)
				s := Span{ID: sp.SpanID, Parent: sp.ParentSpanID, Service: svc, Duration: time.Duration(max(en-st, 0))}
				code := strings.ToUpper(fmt.Sprint(sp.Status.Code))
				s.Error = code == "2" || code == "STATUS_CODE_ERROR"
				for _, a := range sp.Attributes {
					v := a.Value.StringValue
					if v == "" && a.Value.IntValue != nil {
						v = fmt.Sprint(a.Value.IntValue)
					}
					s.Error = s.Error || isError(a.Key, v)
				}
				t = append(t, s)
			}
		}
	}
	return t
}

func client(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// QueryLanguage: the AI prompt's description of this source (ai.QueryHelp).
func (s *Source) QueryLanguage() string {
	return `QUERY LANGUAGE (source "traces"; distributed traces, read-only; the window is the 5 minutes before the evaluation time):
  traces:<service>:p50|p95|p99           latency (seconds) of the service's own entry spans
  traces:<service>:error_ratio           share of those spans that errored (0–1)
  traces:<service>:calls                 how many there were
  traces:<caller>-><callee>:p95|error_ratio|calls   one hop: spans of callee whose parent span is caller's — where a slow or
                                         failing call really is. The document "traces" lists the hops of failing requests.
  No spans = no value ("no data", not evidence that nothing fails). Claim like a metric, e.g. traces:frontend->users:p95 "> 0.5".
`
}
