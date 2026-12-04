package kubestate

import (
	"fmt"
	"testing"
)

func TestReadinessOnly(t *testing.T) {
	dep := `{"kind":"Deployment","metadata":{"name":"web"},"spec":{"replicas":1,"selector":{"matchLabels":{"app":"web"}},"template":{"metadata":{"labels":{"app":"web"}},"spec":{"containers":[{"name":"web","image":"w:1"}]}}}}`
	pod := func(phase, ready, state string) string {
		return fmt.Sprintf(`{"kind":"Pod","metadata":{"name":"web-a","labels":{"app":"web"}},"status":{"phase":%q,"conditions":[{"type":"Ready","status":%q}],"containerStatuses":[{"name":"web","state":%s}]}}`, phase, ready, state)
	}
	for _, tc := range []struct {
		name, pod string
		want      bool
	}{
		{"running, readiness fails", pod("Running", "False", `{"running":{}}`), true},
		{"ready", pod("Running", "True", `{"running":{}}`), false},
		{"pending (cannot run)", pod("Pending", "False", `{"waiting":{"reason":"ContainerCreating"}}`), false},
		{"crash loop", pod("Running", "False", `{"waiting":{"reason":"CrashLoopBackOff"}}`), false},
	} {
		s, err := Parse([]byte(`{"items":[`+dep+`,`+tc.pod+`]}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.ReadinessOnly("web"); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}
