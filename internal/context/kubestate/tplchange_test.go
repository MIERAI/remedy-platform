package kubestate

import (
	"testing"
	"time"
)

func TestTemplateChange(t *testing.T) {
	js := `{"items":[
 {"kind":"Deployment","metadata":{"name":"worker"},"spec":{"replicas":1,"selector":{"matchLabels":{"app":"worker"}},"template":{"metadata":{"labels":{"app":"worker"}},"spec":{"containers":[{"name":"worker","image":"w:1"}]}}}},
 {"kind":"ReplicaSet","metadata":{"name":"worker-a","creationTimestamp":"2026-12-01T00:00:00Z","ownerReferences":[{"kind":"Deployment","name":"worker"}]},
  "spec":{"template":{"spec":{"containers":[{"name":"worker","image":"w:1","env":[{"name":"POLL","value":"5s"}],"readinessProbe":{"httpGet":{"path":"/ready","port":8080}}}]}}}},
 {"kind":"ReplicaSet","metadata":{"name":"worker-b","creationTimestamp":"2026-12-05T09:50:00Z","ownerReferences":[{"kind":"Deployment","name":"worker"}]},
  "spec":{"template":{"spec":{"containers":[{"name":"worker","image":"w:1","env":[{"name":"POLL","value":"10m"}],"readinessProbe":{"exec":{"command":["cat","/ready"]}}}]}}}}
]}`
	s, err := Parse([]byte(js), nil)
	if err != nil {
		t.Fatal(err)
	}
	since := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	tc := s.TemplateChange("worker", since)
	if tc == nil || tc.Container != "worker" || tc.label() != "env+probe" || !tc.Has("probe") || tc.Has("image") {
		t.Fatalf("%+v", tc)
	}
	// negative: the newest ReplicaSet is older than the lookback
	if tc := s.TemplateChange("worker", time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)); tc != nil {
		t.Fatalf("old release: %+v", tc)
	}
}
