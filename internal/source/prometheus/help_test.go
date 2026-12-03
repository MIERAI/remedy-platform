package prometheus

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/port"
)

func TestSeriesTextAndQueryCap(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[
			{"metric":{"__name__":"kube_pod_container_status_last_terminated_reason","pod":"a-1","reason":"Error"},"value":[1,"1"]},
			{"metric":{"__name__":"kube_pod_container_status_last_terminated_reason","pod":"a-2","reason":"OOMKilled"},"value":[1,"2"]},
			{"metric":{"pod":"a-3"},"value":[1,"NaN"]},
			{"metric":{"pod":"a-4"},"value":[1,"0.5"]}]}}`))
	}))
	defer srv.Close()
	s := New("prometheus", srv.URL, WithSeriesText(2), WithMaxQueryLen(50))
	r, err := s.Query(context.Background(), port.Query{Expr: "x"})
	if err != nil {
		t.Fatal(err)
	}
	want := `kube_pod_container_status_last_terminated_reason{pod="a-2",reason="OOMKilled"} = 2
kube_pod_container_status_last_terminated_reason{pod="a-1",reason="Error"} = 1
(+2 more series)`
	if r.Text != want || *r.Value != 2 || r.Series != 4 {
		t.Fatalf("got %q %v %d", r.Text, *r.Value, r.Series)
	}
	if _, err := s.Query(context.Background(), port.Query{Expr: strings.Repeat("x", 51)}); err == nil || calls != 1 {
		t.Fatalf("long query not refused before the request: %v (calls %d)", err, calls)
	}
	// without the option, Text stays empty (rule evidence is unchanged)
	if r, _ := New("p", srv.URL).Query(context.Background(), port.Query{Expr: "x"}); r.Text != "" {
		t.Fatalf("text without WithSeriesText: %q", r.Text)
	}
}

func TestQueryLanguageMatchesBehaviour(t *testing.T) {
	s := New("prom", "http://unused", WithSeriesText(5), WithMaxQueryLen(600))
	h := s.QueryLanguage()
	for _, want := range []string{`QUERY LANGUAGE (source "prom"`, "INSTANT", "MAXIMUM", "up to 5 series", "Max 600 chars",
		"kube_pod_container_status_last_terminated_reason", "histogram_quantile", "re-run", `"at":"start"`, "eval_at",
		"scrape_samples_scraped", "caller side", "no_traffic", "observability_gap"} {
		if !strings.Contains(h, want) {
			t.Errorf("help lacks %q", want)
		}
	}
	if strings.Contains(New("p", "http://unused").QueryLanguage(), "series with their labels") {
		t.Error("help promises a series listing the source does not give")
	}
}
