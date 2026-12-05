package kubestate

import (
	"strings"
	"testing"
	"time"
)

func TestDependencies(t *testing.T) {
	js := `{"items":[
 {"kind":"Deployment","metadata":{"name":"frontend"},"spec":{"replicas":1,"selector":{"matchLabels":{"app":"frontend"}},"template":{"metadata":{"labels":{"app":"frontend"}},"spec":{"containers":[{"name":"web","image":"w:1",
   "env":[{"name":"USERS_URL","value":"http://users:8080/api"},{"name":"CART_ADDR","value":"cart.shop.svc.cluster.local:7070"},
          {"name":"CATALOG_HOST","value":"catalog:3550"},{"name":"PAYMENT_ENDPOINT","value":"https://api.payments.example.com"},
          {"name":"LOG_LEVEL","value":"debug"},{"name":"OTEL_EXPORTER_OTLP_ENDPOINT","value":"http://localhost:4317"},
          {"name":"SELF_URL","value":"http://frontend:8080"}],
   "args":["--currency=http://currency:7000"]}]}}}},
 {"kind":"Service","metadata":{"name":"cart"},"spec":{"selector":{"app":"cart"}}},
 {"kind":"Service","metadata":{"name":"catalog"},"spec":{"selector":{"app":"catalog"}}},
 {"kind":"Service","metadata":{"name":"currency"},"spec":{"selector":{"app":"currency"}}},
 {"kind":"EndpointSlice","metadata":{"name":"cart-x","labels":{"kubernetes.io/service-name":"cart"}},"endpoints":[{"conditions":{"ready":true}}]},
 {"kind":"EndpointSlice","metadata":{"name":"catalog-x","labels":{"kubernetes.io/service-name":"catalog"}},"endpoints":[{"conditions":{"ready":false}}]},
 {"kind":"EndpointSlice","metadata":{"name":"currency-x","labels":{"kubernetes.io/service-name":"currency"}},"endpoints":[{"conditions":{"ready":true}}]}
]}`
	s, err := Parse([]byte(js), nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	f := s.Analyze("shop", "frontend", now.Add(-time.Hour), now)
	got := map[string]Dependency{}
	for _, d := range f.Dependencies {
		got[d.Service] = d
	}
	// users missing, catalog without a Ready endpoint, cart / currency healthy; external, localhost, itself, non-host
	// env values are not dependencies
	if len(got) != 4 || got["users"].Exists || got["catalog"].ReadyEndpoints != 0 || !got["cart"].Exists || got["cart"].ReadyEndpoints != 1 ||
		got["currency"].From != "args" {
		t.Fatalf("%+v", f.Dependencies)
	}
	l := f.Labels()
	if l[LabelDepBroken] != "2" || l[LabelDepBrokenNames] != "catalog+users" || l[LabelDepMissing] != "users" || l[LabelDepBrokenName] != "none" {
		t.Errorf("labels %v", l)
	}
	if !f.Notable() || !strings.Contains(f.Text(), "names Service users (env USERS_URL), which does not exist") {
		t.Errorf("text: %s", f.Text())
	}
	// negative: all dependencies healthy → no fact, nothing notable from them
	f.Dependencies = []Dependency{got["cart"], got["currency"]}
	if l := f.Labels(); l[LabelDepBroken] != "0" || strings.Contains(f.Text(), "Dependency:") {
		t.Errorf("healthy: %v", l)
	}
}
