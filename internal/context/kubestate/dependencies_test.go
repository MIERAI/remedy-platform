package kubestate

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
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

// Host names from the target's connection-error logs are matched to the namespace's Services / workloads: a match is a
// candidate with its check queries; a host of another namespace, an external one or an unknown name gives nothing.
func TestLogNamedDependencies(t *testing.T) {
	enrichWith := func(hosts string) contract.Symptom {
		p := &Provider{Get: &fake{objs: healthy()}, Now: func() time.Time { return t0 }}
		s := contract.Symptom{Kind: "availability-burn", StartsAt: t0.Add(-5 * time.Minute),
			Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web", Labels: map[string]string{labelLogConnHosts: hosts}}}
		if err := p.Enrich(context.Background(), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := enrichWith("api+ghost")
	txt := s.Annotations[AnnotationState]
	if s.Target.Labels[LabelLogDeps] != "api" || !strings.Contains(txt, "Log-named dependency candidate: connection errors in") ||
		!strings.Contains(txt, "name api — Service api exists with 2 Ready endpoint(s)") ||
		!strings.Contains(txt, `kube_endpointslice_endpoints{namespace="shop",endpointslice=~"api-.*",ready="true"}`) ||
		!strings.Contains(txt, `remedy:service_latency_p95:5m{namespace="shop",service="api"}`) || strings.Contains(txt, "ghost") {
		t.Fatalf("labels %v\n%s", s.Target.Labels, txt)
	}
	// negative: the hosts are in another namespace / external / unknown here
	s = enrichWith("payments.billing+api.example+ghost")
	if s.Target.Labels[LabelLogDeps] != "none" || s.Annotations[AnnotationState] != "" {
		t.Fatalf("labels %v\n%s", s.Target.Labels, s.Annotations[AnnotationState])
	}
}
