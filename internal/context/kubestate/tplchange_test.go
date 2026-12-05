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

// A release changed the pods' nodeSelector and now they cannot be scheduled for exactly that reason: restorable.
// Constraints that never changed, or node-side reasons (cordon, resources), are not.
func TestSchedulingRestorable(t *testing.T) {
	rs := func(name, at, ns string) string {
		return `{"kind":"ReplicaSet","metadata":{"name":"` + name + `","creationTimestamp":"` + at + `","ownerReferences":[{"kind":"Deployment","name":"api"}]},
  "spec":{"template":{"spec":{"nodeSelector":{"pool":"` + ns + `"},"containers":[{"name":"api","image":"a:1"}]}}}}`
	}
	parse := func(newNS string) *Snapshot {
		s, err := Parse([]byte(`{"items":[`+rs("api-a", "2026-12-01T00:00:00Z", "general")+`,`+rs("api-b", "2026-12-05T09:50:00Z", newNS)+`]}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	since := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	selector := []PodIssue{{Classes: []string{"node_selector", "taint"}}} // control-plane taint next to the selector
	tc := parse("gpu").TemplateChange("api", since)
	if tc == nil || tc.Container != "" || tc.label() != "node_selector" {
		t.Fatalf("%+v", tc)
	}
	if got := SchedulingRestorable(tc, selector); got != "node_selector" {
		t.Fatalf("restorable: %q", got)
	}
	// negative: the constraint never changed (the new ReplicaSet changed nothing scheduling-related)
	if tc := parse("general").TemplateChange("api", since); tc != nil || SchedulingRestorable(tc, selector) != "" {
		t.Fatalf("never changed: %+v", tc)
	}
	// negative: node-side reasons stay report-only even after a selector change
	for _, cls := range [][]string{{"node_selector", "node_unschedulable"}, {"insufficient_resources"}, {"taint"}} {
		if got := SchedulingRestorable(tc, []PodIssue{{Classes: cls}}); got != "" {
			t.Errorf("%v: restorable %q", cls, got)
		}
	}
}

// A release changed an init container's command: the change names the init container (init_command); an init container
// that never changed gives no change.
func TestTemplateChangeInitContainer(t *testing.T) {
	rs := func(name, at, cmd string) string {
		return `{"kind":"ReplicaSet","metadata":{"name":"` + name + `","creationTimestamp":"` + at + `","ownerReferences":[{"kind":"Deployment","name":"api"}]},
  "spec":{"template":{"spec":{"initContainers":[{"name":"migrate","image":"m:1","command":["migrate","` + cmd + `"]}],"containers":[{"name":"api","image":"a:1"}],
  "volumes":[{"name":"cfg","configMap":{"name":"api-cfg"}}]}}}}`
	}
	parse := func(newCmd string) *Snapshot {
		s, err := Parse([]byte(`{"items":[`+rs("api-a", "2026-12-01T00:00:00Z", "up")+`,`+rs("api-b", "2026-12-05T09:50:00Z", newCmd)+`]}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	since := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	tc := parse("upp").TemplateChange("api", since)
	if tc == nil || !tc.InitContainer || tc.Container != "migrate" || tc.label() != "init_command" {
		t.Fatalf("%+v", tc)
	}
	if tc := parse("up").TemplateChange("api", since); tc != nil {
		t.Fatalf("never changed: %+v", tc)
	}
}
