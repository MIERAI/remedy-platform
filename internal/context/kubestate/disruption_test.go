package kubestate

import (
	"fmt"
	"testing"
	"time"
)

func disruptionSnap(t *testing.T, pods string) *Snapshot {
	t.Helper()
	js := fmt.Sprintf(`{"items":[
 {"kind":"Deployment","metadata":{"name":"geo"},"spec":{"replicas":2,"selector":{"matchLabels":{"app":"geo"}},
  "template":{"metadata":{"labels":{"app":"geo"}},"spec":{"containers":[{"name":"geo","image":"geo:1"}]}}},"status":{"readyReplicas":2}},
 %s]}`, pods)
	s, err := Parse([]byte(js), nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func pod(name, created string, ready bool, cs string) string {
	r := "False"
	if ready {
		r = "True"
	}
	return fmt.Sprintf(`{"kind":"Pod","metadata":{"name":%q,"labels":{"app":"geo"},"creationTimestamp":%q},
  "status":{"phase":"Running","conditions":[{"type":"Ready","status":%q}],"containerStatuses":[%s]}}`, name, created, r, cs)
}

func TestDisruption(t *testing.T) {
	from := time.Date(2026, 12, 4, 9, 50, 0, 0, time.UTC)
	running := `{"name":"geo","ready":true,"restartCount":0,"state":{"running":{}}}`
	killed := `{"name":"geo","ready":true,"restartCount":1,"state":{"running":{}},"lastState":{"terminated":{"exitCode":137,"finishedAt":"2026-12-04T09:55:00Z"}}}`
	for _, tc := range []struct {
		name string
		pods string
		want Disruption
	}{
		{"pod replaced, back", pod("geo-a", "2026-12-01T00:00:00Z", true, running) + "," + pod("geo-b", "2026-12-04T09:56:00Z", true, running),
			Disruption{Created: 1, Recovered: true}},
		{"container killed once, back", pod("geo-a", "2026-12-01T00:00:00Z", true, killed) + "," + pod("geo-b", "2026-12-01T00:00:00Z", true, running),
			Disruption{Terminated: 1, Recovered: true, LastExit: "137"}},
		{"crash loop", pod("geo-a", "2026-12-01T00:00:00Z", false, `{"name":"geo","restartCount":7,"state":{"waiting":{"reason":"CrashLoopBackOff"}},"lastState":{"terminated":{"exitCode":1,"finishedAt":"2026-12-04T09:58:00Z"}}}`) +
			"," + pod("geo-b", "2026-12-01T00:00:00Z", true, running),
			Disruption{Terminated: 1, CrashLoop: true, LastExit: "1"}},
		{"restarting again and again, running right now", pod("geo-a", "2026-12-01T00:00:00Z", true, `{"name":"geo","ready":true,"restartCount":4,"state":{"running":{}},"lastState":{"terminated":{"exitCode":2,"finishedAt":"2026-12-04T09:59:00Z"}}}`) +
			"," + pod("geo-b", "2026-12-01T00:00:00Z", true, running),
			Disruption{Terminated: 1, CrashLoop: true, Recovered: true, LastExit: "2"}},
		{"not back", pod("geo-a", "2026-12-04T09:56:00Z", false, running),
			Disruption{Created: 1}},
	} {
		got := disruptionSnap(t, tc.pods).Disruption("geo", from)
		if got == nil || *got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
