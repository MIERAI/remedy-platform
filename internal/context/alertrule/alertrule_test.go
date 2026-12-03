package alertrule

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

type fakeLister struct {
	rules []prometheus.AlertRule
	err   error
	calls int
}

func (f *fakeLister) AlertRules(context.Context) ([]prometheus.AlertRule, error) {
	f.calls++
	return f.rules, f.err
}

var sloRules = []prometheus.AlertRule{
	{Group: "slo-dev", Name: "SLOMetricAbsent", Query: `absent(http_requests_total{app="api",namespace="storefront-dev",route="GET /products"}) == 1`, Labels: map[string]string{"slo": "storefront-api-availability", "severity": "ticket"}},
	{Group: "slo-prod", Name: "SLOMetricAbsent", Query: `absent(http_requests_total{app="api",namespace="storefront-prod",route="GET /products"}) == 1`, Labels: map[string]string{"slo": "storefront-api-availability", "severity": "ticket"}, Duration: 600},
	{Group: "slo-prod", Name: "SLOMetricAbsent", Query: `absent(http_request_duration_seconds_count{app="api",namespace="storefront-prod",route="GET /products"}) == 1`, Labels: map[string]string{"slo": "storefront-api-latency", "severity": "ticket"}},
	{Group: "other", Name: "KubeJobFailed", Query: `kube_job_failed > 0`, Labels: map[string]string{"severity": "warning"}},
}

func TestMatchPicksTheRuleOfThisAlert(t *testing.T) {
	labels := map[string]string{"alertname": "SLOMetricAbsent", "app": "api", "namespace": "storefront-prod", "route": "GET /products", "slo": "storefront-api-availability", "severity": "ticket"}
	m, more := Match(sloRules, "SLOMetricAbsent", labels)
	if len(m) != 1 || more != 0 || m[0].Group != "slo-prod" || !strings.Contains(m[0].Query, "http_requests_total") {
		t.Fatalf("got %+v more=%d", m, more)
	}
}

func TestMatchStaticLabelMismatchExcludes(t *testing.T) {
	m, _ := Match(sloRules, "SLOMetricAbsent", map[string]string{"alertname": "SLOMetricAbsent", "slo": "nope"})
	if len(m) != 0 {
		t.Fatalf("got %+v", m)
	}
}

func TestMatchCapsCandidates(t *testing.T) {
	var rs []prometheus.AlertRule
	for i := 0; i < 5; i++ {
		rs = append(rs, prometheus.AlertRule{Name: "X", Query: "up == 0"})
	}
	m, more := Match(rs, "X", map[string]string{"alertname": "X"})
	if len(m) != maxRules || more != 2 {
		t.Fatalf("got %d more=%d", len(m), more)
	}
	if txt := Render(m, more); !strings.Contains(txt, "5 alerting rules") || !strings.Contains(txt, "2 more") {
		t.Fatalf("render: %s", txt)
	}
}

func TestEnrichAddsAnnotationAndCaches(t *testing.T) {
	f := &fakeLister{rules: sloRules}
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := &Provider{Src: f, Now: func() time.Time { return now }}
	orig := map[string]string{"summary": "x"}
	s := contract.Symptom{Labels: map[string]string{"alertname": "SLOMetricAbsent", "namespace": "storefront-prod", "route": "GET /products", "slo": "storefront-api-latency"}, Annotations: orig}
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	got := s.Annotations[Annotation]
	if !strings.Contains(got, "http_request_duration_seconds_count") || strings.Contains(got, "http_requests_total") {
		t.Fatalf("annotation: %s", got)
	}
	if _, touched := orig[Annotation]; touched {
		t.Fatal("caller's map modified")
	}
	s2 := contract.Symptom{Labels: map[string]string{"alertname": "KubeJobFailed"}}
	if err := p.Enrich(context.Background(), &s2); err != nil || !strings.Contains(s2.Annotations[Annotation], "kube_job_failed") {
		t.Fatalf("job: %v %v", err, s2.Annotations)
	}
	if f.calls != 1 {
		t.Fatalf("calls = %d, want 1 (cached)", f.calls)
	}
	now = now.Add(DefaultTTL + time.Second)
	_ = p.Enrich(context.Background(), &s2)
	if f.calls != 2 {
		t.Fatalf("calls = %d, want 2 after TTL", f.calls)
	}
}

func TestEnrichNoAlertnameOrNoRule(t *testing.T) {
	f := &fakeLister{err: errors.New("boom")}
	p := New(f)
	s := contract.Symptom{Labels: map[string]string{"x": "y"}}
	if err := p.Enrich(context.Background(), &s); err != nil || f.calls != 0 {
		t.Fatalf("no alertname: err=%v calls=%d", err, f.calls)
	}
	s.Labels["alertname"] = "A"
	if err := p.Enrich(context.Background(), &s); err == nil {
		t.Fatal("want error from lister")
	}
	p = New(&fakeLister{rules: sloRules})
	if err := p.Enrich(context.Background(), &s); err != nil || s.Annotations != nil {
		t.Fatalf("no rule: err=%v ann=%v", err, s.Annotations)
	}
}
