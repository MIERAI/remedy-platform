package signals

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// candSrc answers only queries over one metric family.
type candSrc struct {
	family string
	asked  []string
}

func (s *candSrc) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	s.asked = append(s.asked, expr)
	if strings.Contains(expr, s.family) {
		return []prometheus.Sample{{Value: 12}}, nil
	}
	return nil, nil
}

// Without signals.requests the first request family with data is used: the Prometheus client name when it exists
// (unchanged behaviour), else the OTel names with service_name.
func TestRequestCandidates(t *testing.T) {
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	for family, want := range map[string]string{
		"http_requests_total":             "http_requests_total{",
		"traces_span_metrics_calls_total": `traces_span_metrics_calls_total{service_name="ad",span_kind="SPAN_KIND_SERVER"}`,
		"rpc_server_duration":             `rpc_server_duration_milliseconds_count{service_name="ad"}`,
	} {
		src := &candSrc{family: family}
		l, err := (&Provider{Src: src}).Load(context.Background(), "astro", "ad", at)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(l.RateQuery, want) || l.Rate == nil {
			t.Errorf("%s: rate query %s", family, l.RateQuery)
		}
	}
	// nothing anywhere: the first candidate, no data
	src := &candSrc{family: "nothing"}
	l, _ := (&Provider{Src: src}).Load(context.Background(), "astro", "ad", at)
	if !strings.Contains(l.RateQuery, "http_requests_total") || l.Rate != nil {
		t.Errorf("no data: %s %v", l.RateQuery, l.Rate)
	}
	// a configured template is used as is, without probing
	src = &candSrc{family: "my_requests"}
	l, _ = (&Provider{Src: src, Requests: `sum(rate(my_requests{$selector}[$window]))`}).Load(context.Background(), "astro", "ad", at)
	if !strings.Contains(l.RateQuery, "my_requests") || strings.Contains(strings.Join(src.asked, " "), "http_requests_total") {
		t.Errorf("configured: %s", l.RateQuery)
	}
}
