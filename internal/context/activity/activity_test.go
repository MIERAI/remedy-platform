package activity

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

var (
	start = time.Date(2026, 12, 7, 6, 0, 0, 0, time.UTC)
	eval  = start.Add(4 * time.Minute)
)

// series: one fixture time series with the value the three kinds of query would read from it.
type series struct {
	name   string
	labels map[string]string
	now    float64 // rate / gauge at the evaluation time
	usual  float64 // median minute of the usual hour
	before float64 // gauge at start − gap
}

// fakeTSDB: just enough of an instant-query engine for the query shapes this package sends. It derives the
// "workload" identity in Go (the way the PromQL chain does) and answers by metric name, so the same code can be
// run against fixtures with very different metric names. It also checks every query is well formed enough
// (balanced, short enough for the prometheus source).
type fakeTSDB struct {
	t      *testing.T
	series []series
	asked  []string
}

func identity(l map[string]string) string {
	w := ""
	if j := l["job"]; j != "" {
		w = j[strings.LastIndex(j, "/")+1:]
	}
	for _, k := range []string{"consumergroup", "consumer_group", "service", "service_name"} {
		if l[k] != "" {
			w = l[k]
		}
	}
	if p := l["pod"]; p != "" {
		if m := regexp.MustCompile(`^(.+)-[0-9]+$`).FindStringSubmatch(p); m != nil {
			w = m[1]
		} else if m := regexp.MustCompile(`^(.+?)(?:-[bcdfghjklmnpqrstvwxz2456789]{6,10})?-[bcdfghjklmnpqrstvwxz2456789]{5}$`).FindStringSubmatch(p); m != nil {
			w = m[1]
		}
	}
	return w
}

func balanced(q string) bool {
	d, inStr := 0, false
	for i := 0; i < len(q); i++ {
		switch c := q[i]; {
		case c == '\\' && inStr:
			i++
		case c == '"':
			inStr = !inStr
		case !inStr && (c == '(' || c == '['):
			d++
		case !inStr && (c == ')' || c == ']'):
			d--
		}
		if d < 0 {
			return false
		}
	}
	return d == 0 && !inStr
}

func (f *fakeTSDB) Vector(_ context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	f.asked = append(f.asked, expr)
	if !balanced(expr) || len(expr) > MaxQueryLen {
		f.t.Fatalf("malformed or too long query (%d): %s", len(expr), expr)
	}
	target := regexp.MustCompile(`"workload", "([^"]+)", "", ""`).FindStringSubmatch(expr)[1]
	var out []prometheus.Sample
	if strings.HasPrefix(expr, "group by (__name__)") {
		re := regexp.MustCompile("^(?:" + regexp.MustCompile(`__name__=~"([^"]*)"`).FindStringSubmatch(expr)[1] + ")$")
		seen := map[string]bool{}
		for _, s := range f.series {
			if identity(s.labels) == target && re.MatchString(s.name) && !seen[s.name] {
				seen[s.name] = true
				out = append(out, prometheus.Sample{Labels: map[string]string{"__name__": s.name}, Value: 1})
			}
		}
		return out, nil
	}
	metric := ""
	for _, s := range f.series {
		for _, pat := range []string{`__name__="` + s.name + `"`, `rate(` + s.name + `[`, `(` + s.name + `, "namespace"`} {
			if strings.Contains(expr, pat) && len(s.name) > len(metric) {
				metric = s.name
			}
		}
	}
	rows := map[[2]string]float64{}
	for _, s := range f.series {
		if s.name != metric || identity(s.labels) != target {
			continue
		}
		v := s.now
		switch {
		case strings.HasPrefix(expr, "quantile_over_time"):
			v = s.usual
		case !at.Equal(eval):
			v = s.before
		}
		ns := s.labels["namespace"]
		if ns == "" {
			ns = s.labels["k8s_namespace_name"]
		}
		st := ""
		if strings.Contains(expr, `"st", "$1"`) {
			for _, k := range []string{"http_response_status_code", "http_status_code", "status_code", "status", "code", "response_code", "rpc_grpc_status_code", "rpc_response_status_code", "grpc_code"} {
				if s.labels[k] != "" {
					st = s.labels[k]
					break
				}
			}
		}
		rows[[2]string{ns, st}] += v
	}
	for k, v := range rows {
		out = append(out, prometheus.Sample{Labels: map[string]string{"workload": target, "namespace": k[0], "st": k[1]}, Value: v})
	}
	return out, nil
}

func sym(ns, name string) *contract.Symptom {
	return &contract.Symptom{StartsAt: start, Kind: "freshness-burn",
		Target:      contract.Target{Kind: "k8s-workload", Namespace: ns, Name: name},
		Annotations: map[string]string{contract.AnnotationEvalAt: eval.Format(time.RFC3339)}}
}

func run(t *testing.T, ts []series, ns, name string) (*contract.Symptom, *fakeTSDB) {
	t.Helper()
	f := &fakeTSDB{t: t, series: ts}
	s := sym(ns, name)
	if err := (&Provider{Src: f}).Enrich(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	return s, f
}

func lb(kv ...string) map[string]string {
	m := map[string]string{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

// Fixture A: an OpenTelemetry demo shop. Span metrics and Kafka lag, service identity from service_name /
// consumergroup, namespace from k8s_namespace_name, no pod label anywhere.
func astronomyShop() []series {
	span := func(svc, status string, now, usual float64) series {
		return series{name: "traces_span_metrics_calls_total", now: now, usual: usual,
			labels: lb("service_name", svc, "k8s_namespace_name", "otel-demo", "span_kind", "SPAN_KIND_SERVER", "status_code", status)}
	}
	return []series{
		span("checkout", "STATUS_CODE_UNSET", 3, 5), span("checkout", "STATUS_CODE_ERROR", 2, 0),
		span("cart", "STATUS_CODE_UNSET", 9, 9), span("cart", "STATUS_CODE_ERROR", 5, 0), // another service: must not leak
		{name: "kafka_consumergroup_lag", now: 400, before: 20, labels: lb("consumergroup", "accounting", "topic", "orders")},
		{name: "kafka_consumergroup_lag", now: 0, before: 0, labels: lb("consumergroup", "fraud-detection")},
		{name: "traces_span_metrics_calls_total", now: 0, usual: 4, labels: lb("service_name", "email", "k8s_namespace_name", "otel-demo", "span_kind", "SPAN_KIND_SERVER", "status_code", "STATUS_CODE_UNSET")},
	}
}

// Fixture B: the fault zoo's storefront. Pod-labelled client-library counters, plain http_requests_total.
func storefront() []series {
	return []series{
		{name: "worker_errors_total", now: 1.5, usual: 0, labels: lb("pod", "worker-7d9f8c6b5-xk2pq", "namespace", "storefront")},
		{name: "worker_orders_processed_total", now: 0, usual: 4, labels: lb("pod", "worker-7d9f8c6b5-xk2pq", "namespace", "storefront")},
		{name: "container_memory_failures_total", now: 9, usual: 0, labels: lb("pod", "worker-7d9f8c6b5-xk2pq", "namespace", "storefront")},
		{name: "http_requests_total", now: 20, usual: 20, labels: lb("pod", "api-6f7c9d8b4-m2xkq", "namespace", "storefront", "code", "200")},
		{name: "http_requests_total", now: 0.1, usual: 0, labels: lb("pod", "api-6f7c9d8b4-m2xkq", "namespace", "storefront", "code", "500")},
		{name: "http_requests_total", now: 6, usual: 5, labels: lb("pod", "web-5d8b7c9f6-t4xzr", "namespace", "storefront", "code", "200")},
		{name: "http_requests_total", now: 5, usual: 0.01, labels: lb("pod", "web-5d8b7c9f6-t4xzr", "namespace", "storefront", "code", "503")},
	}
}

func TestAstronomyShopFamilies(t *testing.T) {
	s, f := run(t, astronomyShop(), "otel-demo", "checkout")
	doc := s.Annotations[Annotation]
	for _, want := range []string{"requests [span: traces_span_metrics_calls_total]: 40% of them fail now (usual 0%), 2 failed/s", "claims must be queries"} {
		if !strings.Contains(doc, want) {
			t.Errorf("missing %q in:\n%s", want, doc)
		}
	}
	if strings.Contains(doc, "cart") || strings.Contains(doc, "kafka") {
		t.Fatalf("other workloads leaked:\n%s", doc)
	}
	if got := s.Target.Labels[LabelFailing]; got != "span" {
		t.Fatalf("failing label %q", got)
	}
	if s.Target.Labels[LabelStalled] != "none" || s.Target.Labels[LabelLagging] != "none" {
		t.Fatalf("labels %v", s.Target.Labels)
	}
	if len(f.asked) == 0 {
		t.Fatal("no queries")
	}
	// the consumer group is a target of its own: backlog grew
	s, _ = run(t, astronomyShop(), "otel-demo", "accounting")
	doc = s.Annotations[Annotation]
	if !strings.Contains(doc, "backlog kafka_consumergroup_lag: 400 now, 20 at 05:45") || s.Target.Labels[LabelLagging] != "kafka_consumergroup_lag" {
		t.Fatalf("lag: %v\n%s", s.Target.Labels, doc)
	}
	// a service that stopped getting requests
	s, _ = run(t, astronomyShop(), "otel-demo", "email")
	if !strings.Contains(s.Annotations[Annotation], "requests [span: traces_span_metrics_calls_total]: 0/s now, usual 4/s") || s.Target.Labels[LabelStalled] != "span" {
		t.Fatalf("stall: %v\n%s", s.Target.Labels, s.Annotations[Annotation])
	}
}

func TestStorefrontCounters(t *testing.T) {
	s, _ := run(t, storefront(), "storefront", "worker")
	doc := s.Annotations[Annotation]
	for _, want := range []string{"counter worker_errors_total: 1.5/s now, usual 0/s", "counter worker_orders_processed_total: 0/s now, usual 4/s (work done)"} {
		if !strings.Contains(doc, want) {
			t.Errorf("missing %q in:\n%s", want, doc)
		}
	}
	if strings.Contains(doc, "container_memory") {
		t.Fatalf("infrastructure counter leaked:\n%s", doc)
	}
	if s.Target.Labels[LabelFailing] != "worker_errors_total" || s.Target.Labels[LabelStalled] != "worker_orders_processed_total" {
		t.Fatalf("labels %v", s.Target.Labels)
	}
	// http family on a pod-labelled app: web's 5xx share rose, api's did not (100 failed of 20 req/s: 0.5%)
	s, _ = run(t, storefront(), "storefront", "web")
	if !strings.Contains(s.Annotations[Annotation], "requests [http: http_requests_total]: 45.5% of them fail now (usual 0.2%), 5 failed/s") {
		t.Fatalf("web:\n%s", s.Annotations[Annotation])
	}
	s, _ = run(t, storefront(), "storefront", "api")
	if _, ok := s.Annotations[Annotation]; ok {
		t.Fatalf("api is normal, no document expected:\n%s", s.Annotations[Annotation])
	}
	if s.Target.Labels[LabelSeen] != "1" || s.Target.Labels[LabelFailing] != "none" {
		t.Fatalf("api labels %v", s.Target.Labels)
	}
}

// Nothing found for the target: labels empty, no document, and only the discovery query is sent.
func TestNoMetricsNoDocument(t *testing.T) {
	s, f := run(t, storefront(), "storefront", "report")
	if _, ok := s.Annotations[Annotation]; ok {
		t.Fatal("document without findings")
	}
	if s.Target.Labels[LabelSeen] != "" || s.Target.Labels[LabelFailing] != "" {
		t.Fatalf("labels %v", s.Target.Labels)
	}
	if len(f.asked) != 1 {
		t.Fatalf("queries %d", len(f.asked))
	}
}

// Nothing in this package knows either application: the code files hold no zoo or demo names.
func TestNoApplicationNames(t *testing.T) {
	for _, n := range []string{"storefront", "worker", "checkout", "accounting", "astronomy", "kafka"} {
		for _, f := range Families {
			for _, m := range f.Metrics {
				if strings.Contains(m, n) {
					t.Errorf("family %s metric %s names %s", f.Name, m, n)
				}
			}
		}
		for _, p := range []string{DefaultErrors, DefaultThroughput, DefaultLag, DefaultExclude} {
			if strings.Contains(p, n) {
				t.Errorf("default pattern names %s: %s", n, p)
			}
		}
	}
}

func TestVolumeFloors(t *testing.T) {
	ts := []series{
		{name: "job_errors_total", now: 0.01, usual: 0, labels: lb("pod", "w-7d9f8c6b5-xk2pq")},                // 1.2 events in 2m: noise
		{name: "job_items_processed_total", now: 0, usual: 0.01, labels: lb("pod", "w-7d9f8c6b5-xk2pq")},       // idle before
		{name: "queue_depth", now: 30, before: 1, labels: lb("pod", "w-7d9f8c6b5-xk2pq")},                      // under LagMin
		{name: "http_requests_total", now: 1, usual: 1, labels: lb("pod", "w-7d9f8c6b5-xk2pq", "code", "200")}, // fine
	}
	s, _ := run(t, ts, "ns", "w")
	if _, ok := s.Annotations[Annotation]; ok {
		t.Fatalf("below the floors:\n%s", s.Annotations[Annotation])
	}
}

func TestTruncationAndBounds(t *testing.T) {
	var ts []series
	for i := 0; i < 20; i++ {
		ts = append(ts, series{name: "stage" + string(rune('a'+i)) + "_errors_total", now: 5, usual: 0, labels: lb("pod", "w-7d9f8c6b5-xk2pq")})
	}
	s, _ := run(t, ts, "ns", "w")
	doc := s.Annotations[Annotation]
	if n := strings.Count(doc, "counter stage"); n != DefaultMaxMetrics {
		t.Fatalf("counters shown %d", n)
	}
	if got := strings.Count(s.Target.Labels[LabelFailing], "+") + 1; got != MaxLabelItems {
		t.Fatalf("label items %d: %s", got, s.Target.Labels[LabelFailing])
	}
	if len(doc) > 1500 {
		t.Fatalf("document too long: %d", len(doc))
	}
}

func TestFailedStatus(t *testing.T) {
	for st, want := range map[string]bool{"500": true, "503": true, "5xx": true, "error": true, "200": false, "404": false, "": false} {
		if failedHTTP(st) != want {
			t.Errorf("http %q", st)
		}
	}
	for st, want := range map[string]bool{"0": false, "": false, "OK": false, "ok": false, "14": true, "Unavailable": true} {
		if failedRPC(st) != want {
			t.Errorf("rpc %q", st)
		}
	}
}

func TestBadTargetIgnored(t *testing.T) {
	f := &fakeTSDB{t: t}
	s := sym("ns", "Bad Name")
	if err := (&Provider{Src: f}).Enrich(context.Background(), s); err != nil || len(f.asked) != 0 {
		t.Fatalf("err %v asked %d", err, len(f.asked))
	}
}

// Optional: every query this package sends for the two fixture applications is parsed by promtool (set PROMTOOL, or
// have promtool on PATH). Skipped without it: CI does not depend on an external binary.
func TestQueriesParseWithPromtool(t *testing.T) {
	bin := os.Getenv("PROMTOOL")
	if bin == "" {
		bin, _ = exec.LookPath("promtool")
	}
	if bin == "" {
		t.Skip("promtool not available")
	}
	var b strings.Builder
	b.WriteString("groups:\n- name: g\n  rules:\n")
	n := 0
	for _, c := range []struct {
		ts       []series
		ns, name string
	}{
		{astronomyShop(), "otel-demo", "checkout"}, {astronomyShop(), "otel-demo", "accounting"}, {astronomyShop(), "otel-demo", "email"},
		{storefront(), "storefront", "worker"}, {storefront(), "storefront", "web"}, {storefront(), "storefront", "api"},
		{storefront(), "storefront", "report"},
	} {
		_, f := run(t, c.ts, c.ns, c.name)
		for _, q := range f.asked {
			n++
			fmt.Fprintf(&b, "  - record: r%d\n    expr: %s\n", n, strconv.Quote(q))
		}
	}
	// the families that the fixtures do not exercise (rpc, other http names) are parsed too
	for _, fam := range Families {
		for _, m := range fam.Metrics {
			qn, qu := requestQueries("ns", "some-app", fam, m, time.Hour)
			for _, q := range []string{qn, qu, counterQueryNow(m)} {
				n++
				fmt.Fprintf(&b, "  - record: r%d\n    expr: %s\n", n, strconv.Quote(q))
			}
		}
	}
	file := filepath.Join(t.TempDir(), "rules.yml")
	if err := os.WriteFile(file, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bin, "check", "rules", file).CombinedOutput()
	if err != nil {
		t.Fatalf("promtool rejected a query: %v\n%s", err, out)
	}
	t.Logf("promtool parsed %d expressions", n)
}

func counterQueryNow(m string) string { q, _ := counterQueries("some-app", m, time.Hour); return q }
