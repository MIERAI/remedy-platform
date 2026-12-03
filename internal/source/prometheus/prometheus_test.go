package prometheus

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

func serve(t *testing.T, h func(w http.ResponseWriter, r *http.Request)) *Source {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(h))
	t.Cleanup(srv.Close)
	return New("prometheus", srv.URL+"/", WithTimeout(500*time.Millisecond), WithHeader("Authorization", "Bearer ro"))
}

func reply(body string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

func TestVectorMaxAndSeries(t *testing.T) {
	var got *http.Request
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		reply(`{"status":"success","data":{"resultType":"vector","result":[
			{"metric":{"api":"a","top":"3"},"value":[1700000000.5,"0.93"]},
			{"metric":{"api":"b","top":"3"},"value":[1700000000.5,"0.4"]},
			{"metric":{"api":"c","top":"3"},"value":[1700000000.5,"NaN"]}]}}`)(w, r)
	})
	at := time.Unix(1700000000, 0)
	r, err := s.Query(context.Background(), port.Query{Expr: `factory_hotkey_top_share{top="3"}`, At: at})
	if err != nil {
		t.Fatal(err)
	}
	if r.Value == nil || *r.Value != 0.93 || r.Series != 3 {
		t.Fatalf("got %+v", r)
	}
	if got.Method != http.MethodGet || got.URL.Path != "/api/v1/query" {
		t.Fatalf("request %s %s", got.Method, got.URL.Path)
	}
	if q := got.URL.Query(); q.Get("query") != `factory_hotkey_top_share{top="3"}` || q.Get("time") != "1700000000.000" {
		t.Fatalf("params %v", q)
	}
	if got.Header.Get("Authorization") != "Bearer ro" {
		t.Fatal("header not sent")
	}
}

func TestEmptyVector(t *testing.T) {
	s := serve(t, reply(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	r, err := s.Query(context.Background(), port.Query{Expr: "up"})
	if err != nil || r.Value != nil || r.Series != 0 {
		t.Fatalf("got %+v %v", r, err)
	}
}

func TestOnlyNaN(t *testing.T) {
	s := serve(t, reply(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"NaN"]}]}}`))
	r, err := s.Query(context.Background(), port.Query{Expr: "x"})
	if err != nil || r.Value != nil || r.Series != 1 {
		t.Fatalf("got %+v %v", r, err)
	}
}

func TestScalarAndString(t *testing.T) {
	s := serve(t, reply(`{"status":"success","data":{"resultType":"scalar","result":[1,"+Inf"]}}`))
	r, err := s.Query(context.Background(), port.Query{Expr: "scalar(x)"})
	if err != nil || r.Value == nil || *r.Value <= 1e308 {
		t.Fatalf("got %+v %v", r, err)
	}
	s = serve(t, reply(`{"status":"success","data":{"resultType":"string","result":[1,"hello"]}}`))
	r, err = s.Query(context.Background(), port.Query{Expr: `"hello"`})
	if err != nil || r.Text != "hello" || r.Value != nil {
		t.Fatalf("got %+v %v", r, err)
	}
}

func TestMatrixRejected(t *testing.T) {
	s := serve(t, reply(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
	if _, err := s.Query(context.Background(), port.Query{Expr: "x[5m]"}); err == nil || !strings.Contains(err.Error(), "instant") {
		t.Fatalf("err %v", err)
	}
}

func TestAPIError(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"status":"error","errorType":"bad_data","error":"parse error"}`))
	})
	if _, err := s.Query(context.Background(), port.Query{Expr: "x{"}); err == nil || !strings.Contains(err.Error(), "parse error") {
		t.Fatalf("err %v", err)
	}
	s = serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(502)
		_, _ = w.Write([]byte("bad gateway"))
	})
	if _, err := s.Query(context.Background(), port.Query{Expr: "x"}); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("err %v", err)
	}
}

func TestTimeout(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	})
	s.timeout = 50 * time.Millisecond
	start := time.Now()
	if _, err := s.Query(context.Background(), port.Query{Expr: "x"}); err == nil {
		t.Fatal("want timeout")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("timeout not applied")
	}
}

func TestEmptyQuery(t *testing.T) {
	s := New("p", "http://127.0.0.1:1")
	if _, err := s.Query(context.Background(), port.Query{Expr: " "}); err == nil {
		t.Fatal("want error")
	}
}

func TestVectorLabels(t *testing.T) {
	s := serve(t, reply(`{"status":"success","data":{"resultType":"vector","result":[
		{"metric":{"__name__":"ALERTS","alertname":"FactoryHotKeySkew","api":"inventory.adjust-stock"},"value":[1700000000,"1"]}]}}`))
	v, err := s.Vector(context.Background(), `ALERTS{alertstate="firing"}`, time.Time{})
	if err != nil || len(v) != 1 || v[0].Labels["api"] != "inventory.adjust-stock" || v[0].Value != 1 || v[0].At.Unix() != 1700000000 {
		t.Fatalf("got %+v %v", v, err)
	}
	s = serve(t, reply(`{"status":"success","data":{"resultType":"scalar","result":[1,"1"]}}`))
	if _, err := s.Vector(context.Background(), "1", time.Time{}); err == nil {
		t.Fatal("want error for scalar")
	}
}
