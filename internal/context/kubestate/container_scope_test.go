package kubestate

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
)

func csDeploy() map[string]any {
	d := fxDeploy("worker", fxT0)
	d["spec"].(map[string]any)["selector"] = map[string]any{"matchLabels": map[string]any{"app": "worker"}}
	return d
}

func csPod(name string, init []any, statuses ...any) map[string]any {
	return map[string]any{"kind": "Pod", "metadata": map[string]any{"name": name, "labels": map[string]any{"app": "worker"}},
		"status": map[string]any{"phase": "Running", "containerStatuses": statuses, "initContainerStatuses": init}}
}

func csRunning(name string, ready bool, restarts int, last map[string]any) map[string]any {
	return map[string]any{"name": name, "ready": ready, "restartCount": restarts, "state": map[string]any{"running": map[string]any{"startedAt": fxT0}},
		"lastState": last}
}

func csWaiting(name, reason string) map[string]any {
	return map[string]any{"name": name, "state": map[string]any{"waiting": map[string]any{"reason": reason}}}
}

func TestFailingContainers(t *testing.T) {
	done := map[string]any{"name": "init", "ready": false, "state": map[string]any{"terminated": map[string]any{"exitCode": 0, "reason": "Completed"}}}
	for _, c := range []struct {
		pods []map[string]any
		want string
	}{
		{[]map[string]any{csPod("a", []any{done}, csRunning("worker", true, 0, nil), csRunning("debug", true, 0, nil))}, "none"},
		{[]map[string]any{csPod("a", nil, csWaiting("worker", "CrashLoopBackOff"), csRunning("debug", true, 0, nil))}, "worker"},
		{[]map[string]any{csPod("a", nil, csRunning("worker", false, 0, nil), csWaiting("debug", "ImagePullBackOff"))}, "debug+worker"},
		{[]map[string]any{csPod("a", nil, csWaiting("worker", "ContainerCreating"))}, "none"},
		{[]map[string]any{csPod("a", nil, csRunning("worker", true, 3, map[string]any{"terminated": map[string]any{"exitCode": 1}}))}, "worker"},
		{[]map[string]any{csPod("a", []any{csWaiting("migrate", "CrashLoopBackOff")}), csPod("b", nil, csRunning("worker", true, 0, nil))}, "migrate"},
	} {
		items := []map[string]any{csDeploy()}
		items = append(items, c.pods...)
		got, ok := fxSnap(t, items...).failingContainers("worker")
		if !ok || got != c.want {
			t.Errorf("%v: %q %v, want %q", c.pods, got, ok, c.want)
		}
	}
	if _, ok := fxSnap(t, csDeploy()).failingContainers("other"); ok {
		t.Error("unknown workload")
	}
}

// Off: no label. On: the label, which decide reads.
func TestContainerScopeLabelOnOff(t *testing.T) {
	s := fxSnap(t, csDeploy(), csPod("a", nil, csWaiting("worker", "CrashLoopBackOff")))
	f := s.Analyze("ns", "worker", fxT0, fxT0)
	if l := (&Provider{}).containerScopeLabel(s, f); l != nil {
		t.Fatalf("off: %v", l)
	}
	l := (&Provider{ContainerScope: true}).containerScopeLabel(s, f)
	if l[LabelFailingContainers] != "worker" {
		t.Fatalf("on: %v", l)
	}
	if got := axisrules.FactsOf(l).FailingContainers; len(got) != 1 || got[0] != "worker" {
		t.Fatalf("decide does not read %s: %v", LabelFailingContainers, got)
	}
	if l := (&Provider{ContainerScope: true}).containerScopeLabel(s, s.Analyze("ns", "missing", fxT0, fxT0)); l != nil {
		t.Fatalf("missing workload: %v", l)
	}
}
