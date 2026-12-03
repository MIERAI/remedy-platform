package prometheus

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAlertRules(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/rules" || r.URL.Query().Get("type") != "alert" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"groups":[{"name":"g1","rules":[
			{"type":"alerting","name":"A","query":"up == 0","duration":300,"labels":{"severity":"warning"},"annotations":{"summary":"s"}},
			{"type":"recording","name":"r:x","query":"sum(x)"}]}]}}`))
	}))
	defer srv.Close()
	rs, err := New("p", srv.URL).AlertRules(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || rs[0].Name != "A" || rs[0].Group != "g1" || rs[0].For() != 5*time.Minute || rs[0].Labels["severity"] != "warning" {
		t.Fatalf("got %+v", rs)
	}
}

func TestAlertRulesError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"status":"error","errorType":"internal","error":"x"}`))
	}))
	defer srv.Close()
	if _, err := New("p", srv.URL).AlertRules(context.Background()); err == nil {
		t.Fatal("want error")
	}
}
