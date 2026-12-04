package traces

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// frontend → users (slow / failing) and frontend → cart (fine); users → db.
const jaegerJSON = `{"data":[
 {"spans":[
   {"spanID":"a","processID":"p1","duration":900000,"tags":[]},
   {"spanID":"b","processID":"p2","duration":800000,"references":[{"refType":"CHILD_OF","spanID":"a"}],"tags":[{"key":"error","value":true}]},
   {"spanID":"b2","processID":"p2","duration":5000,"references":[{"refType":"CHILD_OF","spanID":"b"}],"tags":[]},
   {"spanID":"c","processID":"p3","duration":20000,"references":[{"refType":"CHILD_OF","spanID":"a"}],"tags":[{"key":"http.status_code","value":200}]},
   {"spanID":"d","processID":"p4","duration":3000,"references":[{"refType":"CHILD_OF","spanID":"b"}],"tags":[]}],
  "processes":{"p1":{"serviceName":"frontend"},"p2":{"serviceName":"users"},"p3":{"serviceName":"cart"},"p4":{"serviceName":"db"}}},
 {"spans":[
   {"spanID":"a","processID":"p1","duration":100000,"tags":[]},
   {"spanID":"b","processID":"p2","duration":60000,"references":[{"refType":"CHILD_OF","spanID":"a"}],"tags":[{"key":"otel.status_code","value":"OK"}]}],
  "processes":{"p1":{"serviceName":"frontend"},"p2":{"serviceName":"users"}}}
]}`

func jaeger(t *testing.T) (*Source, *[]string) {
	t.Helper()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/traces" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		asked = append(asked, r.URL.RawQuery)
		_, _ = w.Write([]byte(jaegerJSON))
	}))
	t.Cleanup(srv.Close)
	return &Source{B: &Jaeger{URL: srv.URL}}, &asked
}

func q(t *testing.T, s *Source, expr string) port.Result {
	t.Helper()
	r, err := s.Query(context.Background(), port.Query{Source: SourceName, Expr: expr, At: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestJaegerStats(t *testing.T) {
	s, asked := jaeger(t)
	for _, tc := range []struct {
		expr string
		want float64
	}{
		{"traces:frontend->users:p95", 0.8},
		{"traces:frontend->users:p50", 0.06},
		{"traces:frontend->users:error_ratio", 0.5},
		{"traces:frontend->users:calls", 2},
		{"traces:frontend->cart:error_ratio", 0},
		{"traces:users:calls", 2}, // entry spans only: b2 (users → users) does not count again
		{"traces:users->db:p99", 0.003},
	} {
		r := q(t, s, tc.expr)
		if r.Value == nil || *r.Value != tc.want {
			t.Errorf("%s: %v, want %v", tc.expr, r.Value, tc.want)
		}
	}
	if r := q(t, s, "traces:frontend->nobody:p95"); r.Value != nil || r.Text != "no spans" {
		t.Errorf("no spans: %+v", r)
	}
	// the window ends at the evaluation time: re-running a claim at the same time asks the same thing
	if a := *asked; len(a) < 2 || a[0] != a[1] || !strings.Contains(a[0], "service=frontend") || !strings.Contains(a[0], "end=1796378400000000") {
		t.Errorf("asked %v", a)
	}
}

func TestParse(t *testing.T) {
	for _, bad := range []string{"traces:Front:p95", "traces:a:p90", "traces:a->:p95", `traces:a{x="1"}:p95`, "logs:a", "traces:a b:p95"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if x, err := Parse("traces:front-end.v2->users:error_ratio"); err != nil || x.Service != "front-end.v2" || x.Callee != "users" {
		t.Errorf("%+v %v", x, err)
	}
}

func TestTempo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/search":
			if !strings.Contains(r.URL.Query().Get("tags"), "service.name=frontend") {
				t.Errorf("tags %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"traces":[{"traceID":"abc1"},{"traceID":"../x"}]}`))
		case "/api/traces/abc1":
			_, _ = w.Write([]byte(`{"batches":[
 {"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"frontend"}}]},"scopeSpans":[{"spans":[
   {"spanId":"a","startTimeUnixNano":"1000000000","endTimeUnixNano":"2000000000","status":{}}]}]},
 {"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"users"}}]},"scopeSpans":[{"spans":[
   {"spanId":"b","parentSpanId":"a","startTimeUnixNano":"1000000000","endTimeUnixNano":"1900000000","status":{"code":2}}]}]}]}`))
		default:
			t.Errorf("path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s := &Source{B: &Tempo{URL: srv.URL}}
	if r := q(t, s, "traces:frontend->users:error_ratio"); r.Value == nil || *r.Value != 1 {
		t.Fatalf("%+v", r)
	}
	if r := q(t, s, "traces:frontend->users:p95"); r.Value == nil || *r.Value != 0.9 {
		t.Fatalf("%+v", r)
	}
}

func TestSummaryDocument(t *testing.T) {
	s, _ := jaeger(t)
	sy := contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "frontend"},
		Annotations: map[string]string{contract.AnnotationEvalAt: "2026-12-04T10:00:00Z"}}
	if err := (&Provider{S: s}).Enrich(context.Background(), &sy); err != nil {
		t.Fatal(err)
	}
	doc := sy.Annotations[Annotation]
	lines := strings.Split(doc, "\n")
	if len(lines) < 3 || !strings.Contains(lines[1], "frontend -> users: 1 calls, p95 0.800s, 1 errors") {
		t.Fatalf("%s", doc)
	}
	// no traces: says so, not "healthy"
	if got := Summary(nil, "web", 5*time.Minute); !strings.Contains(got, "no data") {
		t.Fatal(got)
	}
}
