// Package prometheus: a read-only port.Source over the Prometheus HTTP API (instant queries only:
// GET /api/v1/query). A vector answers with the max over its series (Series = number of series), a
// scalar with its value, a string with Text; an empty vector leaves Value nil. WithSeriesText also
// lists the top series with their labels in Text (for the AI diagnoser, which needs to see which pod).
package prometheus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// DefaultTimeout bounds one query (client side; also sent to Prometheus as the query timeout).
const DefaultTimeout = 15 * time.Second

// maxBody caps how much of a response is read: evidence is aggregates, not dumps.
const maxBody = 8 << 20

// DefaultMaxQueryLen bounds the length of a query expression (WithMaxQueryLen changes it).
const DefaultMaxQueryLen = 4096

// Source talks to one Prometheus (or anything speaking its query API: Thanos, VictoriaMetrics, GMP proxy).
type Source struct {
	name    string
	base    string
	client  *http.Client
	timeout time.Duration
	header  http.Header
	maxLen  int
	series  int // WithSeriesText: series listed in Text
}

// Option configures a Source.
type Option func(*Source)

// WithTimeout sets the per-query timeout (default DefaultTimeout).
func WithTimeout(d time.Duration) Option { return func(s *Source) { s.timeout = d } }

// WithHTTPClient replaces the HTTP client (tests, custom transports).
func WithHTTPClient(c *http.Client) Option { return func(s *Source) { s.client = c } }

// WithMaxQueryLen caps the length of a query expression (default DefaultMaxQueryLen).
func WithMaxQueryLen(n int) Option { return func(s *Source) { s.maxLen = n } }

// WithSeriesText lists up to n series of a vector result in Text, highest value first, as
// `metric{label="value",...} = value` (labels truncated; at most ~1000 chars in all).
func WithSeriesText(n int) Option { return func(s *Source) { s.series = n } }

// WithHeader adds a request header (e.g. Authorization for a read-only token).
func WithHeader(k, v string) Option { return func(s *Source) { s.header.Set(k, v) } }

// New returns a source named name for the Prometheus at baseURL (e.g. http://kps-prometheus.monitoring:9090).
func New(name, baseURL string, opts ...Option) *Source {
	s := &Source{name: name, base: strings.TrimRight(baseURL, "/"), client: &http.Client{}, timeout: DefaultTimeout, header: http.Header{}, maxLen: DefaultMaxQueryLen}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *Source) Name() string { return s.name }

// Sample: one series of an instant vector.
type Sample struct {
	Labels map[string]string
	Value  float64
	At     time.Time
}

// Query implements port.Source.
func (s *Source) Query(ctx context.Context, q port.Query) (port.Result, error) {
	d, err := s.do(ctx, q.Expr, q.At)
	if err != nil {
		return port.Result{}, err
	}
	switch d.ResultType {
	case "vector":
		var vs []vecSample
		if err := json.Unmarshal(d.Result, &vs); err != nil {
			return port.Result{}, fmt.Errorf("prometheus: decode vector: %w", err)
		}
		r := port.Result{Series: len(vs)}
		listed := make([]Sample, 0, len(vs))
		for _, v := range vs {
			f, err := parseValue(v.Value)
			if err != nil {
				return port.Result{}, err
			}
			listed = append(listed, Sample{Labels: v.Metric, Value: f})
			if math.IsNaN(f) {
				continue // NaN (e.g. histogram_quantile without traffic) carries no number
			}
			if r.Value == nil || f > *r.Value {
				f := f
				r.Value = &f
			}
		}
		if s.series > 0 {
			r.Text = seriesText(listed, s.series)
		}
		return r, nil
	case "scalar":
		var p []json.RawMessage
		if err := json.Unmarshal(d.Result, &p); err != nil {
			return port.Result{}, fmt.Errorf("prometheus: decode scalar: %w", err)
		}
		f, err := parseValue(p)
		if err != nil {
			return port.Result{}, err
		}
		if math.IsNaN(f) {
			return port.Result{}, nil
		}
		return port.Result{Value: &f, Series: 1}, nil
	case "string":
		var p []json.RawMessage
		if err := json.Unmarshal(d.Result, &p); err != nil || len(p) != 2 {
			return port.Result{}, fmt.Errorf("prometheus: decode string result")
		}
		var t string
		_ = json.Unmarshal(p[1], &t)
		return port.Result{Text: t, Series: 1}, nil
	default:
		return port.Result{}, fmt.Errorf("prometheus: unsupported result type %q (instant queries only)", d.ResultType)
	}
}

// Vector runs an instant query that must return a vector and gives every series with its labels
// (the alert scanner needs the labels of ALERTS; port.Source only carries the max).
func (s *Source) Vector(ctx context.Context, expr string, at time.Time) ([]Sample, error) {
	d, err := s.do(ctx, expr, at)
	if err != nil {
		return nil, err
	}
	if d.ResultType != "vector" {
		return nil, fmt.Errorf("prometheus: %q returned %s, want vector", expr, d.ResultType)
	}
	var vs []vecSample
	if err := json.Unmarshal(d.Result, &vs); err != nil {
		return nil, fmt.Errorf("prometheus: decode vector: %w", err)
	}
	out := make([]Sample, 0, len(vs))
	for _, v := range vs {
		f, err := parseValue(v.Value)
		if err != nil {
			return nil, err
		}
		ts, _ := parseTime(v.Value)
		out = append(out, Sample{Labels: v.Metric, Value: f, At: ts})
	}
	return out, nil
}

type apiResponse struct {
	Status    string          `json:"status"`
	Data      json.RawMessage `json:"data"`
	ErrorType string          `json:"errorType"`
	Error     string          `json:"error"`
}

type data struct {
	ResultType string          `json:"resultType"`
	Result     json.RawMessage `json:"result"`
}

type vecSample struct {
	Metric map[string]string `json:"metric"`
	Value  []json.RawMessage `json:"value"`
}

func (s *Source) do(ctx context.Context, expr string, at time.Time) (data, error) {
	if strings.TrimSpace(expr) == "" {
		return data{}, errors.New("prometheus: empty query")
	}
	if s.maxLen > 0 && len(expr) > s.maxLen {
		return data{}, fmt.Errorf("prometheus: query longer than %d chars", s.maxLen)
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	v := url.Values{"query": {expr}, "timeout": {s.timeout.String()}}
	if !at.IsZero() {
		v.Set("time", strconv.FormatFloat(float64(at.UnixMilli())/1000, 'f', 3, 64))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+"/api/v1/query?"+v.Encode(), nil)
	if err != nil {
		return data{}, err
	}
	for k, vs := range s.header {
		req.Header[k] = vs
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return data{}, fmt.Errorf("prometheus %s: %w", s.name, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return data{}, fmt.Errorf("prometheus %s: read: %w", s.name, err)
	}
	var r apiResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return data{}, fmt.Errorf("prometheus %s: HTTP %d, not an API response", s.name, resp.StatusCode)
	}
	if r.Status != "success" {
		return data{}, fmt.Errorf("prometheus %s: %s: %s", s.name, r.ErrorType, r.Error)
	}
	var d data
	if err := json.Unmarshal(r.Data, &d); err != nil {
		return data{}, fmt.Errorf("prometheus %s: decode data: %w", s.name, err)
	}
	return d, nil
}

// parseValue: [ <unix time>, "<value>" ] → value (Prometheus encodes numbers as strings, incl. NaN / +Inf).
func parseValue(p []json.RawMessage) (float64, error) {
	if len(p) != 2 {
		return 0, fmt.Errorf("prometheus: malformed sample")
	}
	var s string
	if err := json.Unmarshal(p[1], &s); err != nil {
		return 0, fmt.Errorf("prometheus: malformed sample value: %w", err)
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("prometheus: sample value %q: %w", s, err)
	}
	return f, nil
}

func parseTime(p []json.RawMessage) (time.Time, error) {
	if len(p) != 2 {
		return time.Time{}, fmt.Errorf("prometheus: malformed sample")
	}
	var f float64
	if err := json.Unmarshal(p[0], &f); err != nil {
		return time.Time{}, err
	}
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*1e9)).UTC(), nil
}

// seriesText: the top n series (highest value first, NaN last), one per line.
func seriesText(ss []Sample, n int) string {
	sort.SliceStable(ss, func(i, j int) bool {
		a, b := ss[i].Value, ss[j].Value
		if math.IsNaN(a) != math.IsNaN(b) {
			return !math.IsNaN(a)
		}
		if a != b {
			return a > b
		}
		return labelString(ss[i].Labels) < labelString(ss[j].Labels)
	})
	var b strings.Builder
	for i, smp := range ss {
		if i >= n || b.Len() > 1000 {
			fmt.Fprintf(&b, "(+%d more series)", len(ss)-i)
			break
		}
		fmt.Fprintf(&b, "%s = %s\n", labelString(smp.Labels), strconv.FormatFloat(smp.Value, 'g', 10, 64))
	}
	return strings.TrimRight(b.String(), "\n")
}

// plumbingLabels: labels added by the scrape (which exporter, which container id, which image) —
// noise for a diagnosis, and they crowd the listing. Dropped from the series text only.
var plumbingLabels = map[string]bool{"endpoint": true, "instance": true, "job": true, "service": true, "uid": true,
	"id": true, "image": true, "name": true, "metrics_path": true, "prometheus": true}

// labelString: metric{a="b",...} with sorted labels (scrape plumbing dropped), values truncated to 80 chars.
func labelString(ls map[string]string) string {
	keys := make([]string, 0, len(ls))
	for k := range ls {
		if k != "__name__" && !plumbingLabels[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := ls[k]
		if len(v) > 80 {
			v = v[:80] + "…"
		}
		parts = append(parts, fmt.Sprintf("%s=%q", k, v))
	}
	return ls["__name__"] + "{" + strings.Join(parts, ",") + "}"
}
