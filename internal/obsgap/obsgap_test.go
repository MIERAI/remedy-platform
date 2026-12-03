package obsgap

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

func TestParse(t *testing.T) {
	s, err := ParseAbsent(`absent(http_requests_total{namespace="storefront-prod", app="api",route="GET /{$}"}) == 1`)
	if err != nil {
		t.Fatal(err)
	}
	if s.Metric != "http_requests_total" || len(s.Matchers) != 3 || s.Matchers[2].Value != "GET /{$}" {
		t.Fatalf("%+v", s)
	}
	if got := s.Without("route").String(); got != `http_requests_total{namespace="storefront-prod",app="api"}` {
		t.Fatal(got)
	}
	ms, err := ParseMatchers(`app="web", route="POST /orders", result!~'ok|x'`)
	if err != nil || len(ms) != 3 || ms[2].Op != "!~" || ms[2].Value != "ok|x" {
		t.Fatalf("%+v %v", ms, err)
	}
	for _, bad := range []string{`app=web`, `app="x`, `="x"`, `app "x"`} {
		if _, err := ParseMatchers(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

// fake: answers by the first registered substring found in the expression ("" key = default empty).
type fake map[string][]prometheus.Sample

func (f fake) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	best := ""
	for k := range f {
		if strings.Contains(expr, k) && len(k) > len(best) {
			best = k
		}
	}
	if best == "" {
		return nil, nil
	}
	return f[best], nil
}

func one(v float64, l ...string) []prometheus.Sample {
	m := map[string]string{}
	for i := 0; i+1 < len(l); i += 2 {
		m[l[i]] = l[i+1]
	}
	return []prometheus.Sample{{Labels: m, Value: v}}
}

func defs(t *testing.T) *Defs {
	d, errs := LoadDefs("testdata/defs", "")
	if len(errs) > 0 || len(d.Apps) != 1 {
		t.Fatalf("%v %+v", errs, d)
	}
	return d
}

func input(t *testing.T, d *Defs, slo, ns string) Input {
	a, s := d.Find(slo)
	if s == nil {
		t.Fatalf("no %s", slo)
	}
	sel, err := a.Selector(*s, ns)
	if err != nil {
		t.Fatal(err)
	}
	return Input{SLO: slo, Namespace: ns, At: time.Date(2026, 11, 25, 2, 11, 48, 0, time.UTC), Selector: sel}
}

var callers = &Callers{Metric: "upstream_requests_total", Label: "upstream"}

// A report-only instance's 2026-11-25 incidents: api scraped, 0 samples, web calls only catalog → idle_target in every
// environment → retire both api SLOs (what gitops-manifests #194 did by hand). One gap for all six.
func TestIdleTargetRetires(t *testing.T) {
	d := defs(t)
	q := fake{
		`up{namespace="storefront-`:                    one(1, "pod", "api-1"),
		`scrape_samples_scraped`:                       one(0),
		`count by (upstream) (upstream_requests_total`: one(1, "upstream", "catalog"),
		`count(upstream_requests_total{`:               one(4),
	}
	c := &Classifier{Q: q, Source: "prometheus", Callers: callers}
	p := &Planner{C: c, Defs: d}
	keys := map[string]bool{}
	for _, slo := range []string{"storefront-api-availability", "storefront-api-latency"} {
		for _, env := range []string{"dev", "staging", "prod"} {
			v, err := c.Classify(context.Background(), input(t, d, slo, "storefront-"+env))
			if err != nil {
				t.Fatal(err)
			}
			if v.Kind != KindIdleTarget || v.Side != SideAlert || v.Target != "api" {
				t.Fatalf("%s %s: %+v", slo, env, v)
			}
			g, err := p.Plan(context.Background(), v)
			if err != nil {
				t.Fatal(err)
			}
			if g.Fix == nil || g.Fix.Op != OpRetireSLO || g.ReportOnly != "" || g.Fix.File != "storefront/app.yaml" {
				t.Fatalf("%+v", g)
			}
			if got := strings.Join(g.SLOs, ","); got != "api-availability,api-latency" {
				t.Fatal(got)
			}
			if g.Verify == nil || !strings.Contains(g.Verify.Query, `slo=~"storefront-api-availability|storefront-api-latency"`) {
				t.Fatalf("%+v", g.Verify)
			}
			keys[g.Key] = true
			if !strings.Contains(g.Markdown(), "目标没有流量") {
				t.Fatal(g.Markdown())
			}
		}
	}
	if len(keys) != 1 {
		t.Fatalf("one gap expected, got %v", keys)
	}
}

func TestIdleOnlySomeEnvs(t *testing.T) {
	d := defs(t)
	q := fake{
		`up{namespace="storefront-`:                                                one(1),
		`count by (upstream) (upstream_requests_total`:                             one(1, "upstream", "catalog"),
		`count(upstream_requests_total{`:                                           one(4),
		`upstream_requests_total{namespace="storefront-prod",upstream="api"}[30m]`: one(120),
	}
	c := &Classifier{Q: q, Callers: callers}
	v, err := c.Classify(context.Background(), input(t, d, "storefront-api-latency", "storefront-dev"))
	if err != nil || v.Kind != KindIdleTarget {
		t.Fatalf("%+v %v", v, err)
	}
	g, err := (&Planner{C: c, Defs: d}).Plan(context.Background(), v)
	if err != nil {
		t.Fatal(err)
	}
	if g.Fix == nil || g.Fix.Op != OpSetEnvironments || g.Envs["prod"] != "busy" || g.Envs["dev"] != "idle" {
		t.Fatalf("%+v", g)
	}
}

func TestExportBrokenIsAppSide(t *testing.T) {
	d := defs(t)
	q := fake{
		`up{namespace="storefront-`: one(1),
		`upstream_requests_total{namespace="storefront-prod",upstream="api"}`: one(300),
	}
	c := &Classifier{Q: q, Callers: callers}
	v, err := c.Classify(context.Background(), input(t, d, "storefront-api-availability", "storefront-prod"))
	if err != nil || v.Kind != KindExportBroken || v.Side != SideApp || v.Suggestion == "" {
		t.Fatalf("%+v %v", v, err)
	}
	g, _ := (&Planner{C: c, Defs: d}).Plan(context.Background(), v)
	if g.Fix != nil || g.ReportOnly == "" || g.Key != "export_broken/storefront/api" {
		t.Fatalf("%+v", g)
	}
}

func TestNotScrapedAndUndetermined(t *testing.T) {
	d := defs(t)
	c := &Classifier{Q: fake{}, Callers: callers}
	v, _ := c.Classify(context.Background(), input(t, d, "storefront-api-availability", "storefront-prod"))
	if v.Kind != KindNotScraped || v.Side != SideApp {
		t.Fatalf("%+v", v)
	}
	// scraped, no metric, no caller config → undetermined
	c = &Classifier{Q: fake{`up{`: one(1)}}
	v, _ = c.Classify(context.Background(), input(t, d, "storefront-api-availability", "storefront-prod"))
	if v.Kind != KindUndetermined {
		t.Fatalf("%+v", v)
	}
	// caller metric missing entirely → undetermined too
	c = &Classifier{Q: fake{`up{`: one(1)}, Callers: callers}
	v, _ = c.Classify(context.Background(), input(t, d, "storefront-api-availability", "storefront-prod"))
	if v.Kind != KindUndetermined {
		t.Fatalf("%+v", v)
	}
}

func TestLabelDrift(t *testing.T) {
	d := defs(t)
	q := fake{
		`up{`: one(1),
		`count(http_requests_total{namespace="storefront-prod",app="api"})`:             one(3),
		`count by (route) (http_requests_total{namespace="storefront-prod",app="api"})`: append(one(1, "route", "GET /products/{id}"), one(1, "route", "POST /x")...),
		`offset 24h`: append(one(1, "route", "GET /products"), one(1, "route", "POST /x")...),
	}
	c := &Classifier{Q: q, Callers: callers}
	v, err := c.Classify(context.Background(), input(t, d, "storefront-api-availability", "storefront-prod"))
	if err != nil || v.Kind != KindLabelDrift || v.To != "GET /products/{id}" || v.Side != SideAlert {
		t.Fatalf("%+v %v", v, err)
	}
	g, _ := (&Planner{C: c, Defs: d}).Plan(context.Background(), v)
	if g.Fix == nil || g.Fix.Op != OpSetMatcher || g.Fix.Fields["to"] != "GET /products/{id}" {
		t.Fatalf("%+v", g)
	}
	// two new values: not mechanical
	q[`count by (route) (http_requests_total{namespace="storefront-prod",app="api"})`] = append(one(1, "route", "a"), one(1, "route", "b")...)
	v, _ = c.Classify(context.Background(), input(t, d, "storefront-api-availability", "storefront-prod"))
	if v.Kind != KindUndetermined {
		t.Fatalf("%+v", v)
	}
}

func TestAlreadyFixed(t *testing.T) {
	d := defs(t)
	d.Apps[0].SLOs = d.Apps[0].SLOs[:2] // web-* only: api's SLOs retired
	v := Verdict{Kind: KindIdleTarget, Side: SideAlert, SLO: "storefront-api-latency", Namespace: "storefront-prod", Target: "api"}
	g, err := (&Planner{C: &Classifier{Q: fake{}}, Defs: d}).Plan(context.Background(), v)
	if err != nil || g.Fixed == "" || g.Fix != nil || g.Key != "idle_target/storefront/api" {
		t.Fatalf("%+v %v", g, err)
	}
}

func TestPresent(t *testing.T) {
	d := defs(t)
	c := &Classifier{Q: fake{`count(http_requests_total{namespace="storefront-prod",app="api",route="GET /products"})`: one(2)}}
	v, _ := c.Classify(context.Background(), input(t, d, "storefront-api-availability", "storefront-prod"))
	if v.Kind != KindPresent {
		t.Fatalf("%+v", v)
	}
}
