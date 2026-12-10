package kubestate

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func pending(objs map[string][]map[string]any, name string, statuses []any) {
	p := find(objs, "Pod", name)
	p["metadata"].(map[string]any)["creationTimestamp"] = ts(-10 * time.Minute)
	p["status"] = map[string]any{"phase": "Pending", "conditions": []any{
		map[string]any{"type": "PodScheduled", "status": "True"}, map[string]any{"type": "Initialized", "status": "True"}},
		"containerStatuses": statuses}
}

func waitingStatus(name, reason, msg string) []any {
	return []any{map[string]any{"name": name, "state": map[string]any{"waiting": map[string]any{"reason": reason, "message": msg}}}}
}

func podEvent(pod, reason, msg string, count int, at time.Duration) map[string]any {
	return map[string]any{"type": "Warning", "reason": reason, "message": msg, "count": count,
		"involvedObject": map[string]any{"kind": "Pod", "name": pod}, "lastTimestamp": ts(at)}
}

func TestBlockedFailedMountIsEvidence(t *testing.T) {
	objs := healthy()
	pending(objs, "web-5d8f9c7b4-bbbbb", waitingStatus("web", "ContainerCreating", ""))
	f := &fake{objs: objs, events: []map[string]any{
		podEvent("web-5d8f9c7b4-bbbbb", "FailedMount", `MountVolume.SetUp failed for volume "cfg" : configmap "web-config" not found`, 14, -time.Minute)}}
	s := enrich(t, f, "pod-not-ready", "web")
	txt := s.Annotations[AnnotationState]
	for _, want := range []string{"1 pod(s) (e.g. web-5d8f9c7b4-bbbbb) blocked [pod status]", "waiting ContainerCreating",
		"[event Pod FailedMount ×14, last 09:59:00]", `configmap "web-config" not found`} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q in:\n%s", want, txt)
		}
	}
	l := s.Target.Labels
	if l[LabelBlocked] != "1" || l[LabelBlockedReason] != "mount" {
		t.Errorf("labels %v", l)
	}
	// the event is shown once (with the pod), not again as a workload event
	if strings.Count(txt, "[event Pod FailedMount") != 1 {
		t.Errorf("event repeated:\n%s", txt)
	}
}

func TestBlockedImagePullAndCrashLoop(t *testing.T) {
	objs := healthy()
	pending(objs, "web-5d8f9c7b4-aaaaa", waitingStatus("web", "ImagePullBackOff", `Back-off pulling image "registry/web:v9"`))
	st := waitingStatus("web", "CrashLoopBackOff", "back-off 5m0s restarting failed container=web pod=web-5d8f9c7b4-bbbbb")
	st[0].(map[string]any)["lastState"] = map[string]any{"terminated": map[string]any{"reason": "Error", "exitCode": 3, "message": "password=hunter2 boom"}}
	pending(objs, "web-5d8f9c7b4-bbbbb", st)
	s := enrich(t, &fake{objs: objs}, "pod-not-ready", "web")
	txt := s.Annotations[AnnotationState]
	if !strings.Contains(txt, "waiting ImagePullBackOff") || !strings.Contains(txt, "last terminated: Error (exit code 3)") {
		t.Fatalf("text:\n%s", txt)
	}
	if strings.Contains(txt, "hunter2") || !strings.Contains(txt, "password=***") {
		t.Errorf("termination message not redacted:\n%s", txt)
	}
	if l := s.Target.Labels; l[LabelBlocked] != "2" || l[LabelBlockedReason] != "crashloop+image_pull" {
		t.Errorf("labels %v", l)
	}
}

func TestBlockedFoldsPodsAndBoundsText(t *testing.T) {
	objs := healthy()
	var evs []map[string]any
	for _, n := range []string{"web-5d8f9c7b4-aaaaa", "web-5d8f9c7b4-bbbbb"} {
		pending(objs, n, waitingStatus("web", "ContainerCreating", ""))
		// five kinds of events per pod, each message very long
		for i, r := range []string{"FailedMount", "FailedAttachVolume", "FailedCreatePodSandBox", "Failed", "BackOff"} {
			evs = append(evs, podEvent(n, r, strings.Repeat("x", 600)+" "+n, 1, -time.Duration(i)*time.Minute))
		}
	}
	s := enrich(t, &fake{objs: objs, events: evs}, "pod-not-ready", "web")
	txt := s.Annotations[AnnotationState]
	if !strings.Contains(txt, "2 pod(s) (e.g. web-5d8f9c7b4-aaaaa) blocked") {
		t.Fatalf("pods not folded:\n%s", txt)
	}
	if strings.Count(txt, "[event Pod") != blockedMaxEvents || !strings.Contains(txt, "+2 more event kinds") {
		t.Errorf("events not bounded:\n%s", txt)
	}
	for _, line := range strings.Split(txt, "\n") {
		if strings.Contains(line, "blocked [pod status]") && len(line) > 1200 {
			t.Errorf("line of %d chars", len(line))
		}
	}
	if s.Target.Labels[LabelBlocked] != "2" {
		t.Errorf("labels %v", s.Target.Labels)
	}
}

func TestBlockedGroupCapAndFreshPods(t *testing.T) {
	objs := healthy()
	// young ContainerCreating is normal start-up
	p := find(objs, "Pod", "web-5d8f9c7b4-aaaaa")
	p["metadata"].(map[string]any)["creationTimestamp"] = ts(-5 * time.Second)
	p["status"] = map[string]any{"phase": "Pending", "conditions": []any{map[string]any{"type": "PodScheduled", "status": "True"}},
		"containerStatuses": waitingStatus("web", "ContainerCreating", "")}
	s := enrich(t, &fake{objs: objs}, "pod-not-ready", "web")
	if _, ok := s.Annotations[AnnotationState]; ok || s.Target.Labels[LabelBlocked] != "0" || s.Target.Labels[LabelBlockedReason] != "none" {
		t.Fatalf("fresh pod flagged: %v %v", s.Annotations, s.Target.Labels)
	}
	// more distinct groups than the cap
	for i, n := range []string{"web-5d8f9c7b4-aaaaa", "web-5d8f9c7b4-bbbbb"} {
		pending(objs, n, waitingStatus("web", "ErrImagePull", strings.Repeat("m", i+1)))
	}
	var w WorkloadFacts
	snap, err := Parse(mustJSON(t, objs), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < blockedMaxGroups+2; i++ {
		pp := snap.Pods[0]
		pp.Metadata.Name = "web-x" + strings.Repeat("a", i)
		pp.Status.ContainerStatuses = []containerStatus{{Name: "web", State: containerState{Waiting: &struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}{"ErrImagePull", "m" + strings.Repeat("z", i)}}}}
		snap.Pods = append(snap.Pods, pp)
	}
	w.Blocked, _, _ = snap.blockedPods(snap.Pods, t0.Add(-time.Hour), t0)
	if len(w.Blocked) != blockedMaxGroups+1 || !strings.Contains(w.Blocked[blockedMaxGroups].Detail, "more groups") {
		t.Fatalf("groups: %d %+v", len(w.Blocked), w.Blocked)
	}
}

func TestBlockedIgnoresInitAndUnschedulable(t *testing.T) {
	objs := healthy()
	unschedulable(objs, "web-5d8f9c7b4-bbbbb", "0/1 nodes are available: 1 Insufficient cpu.")
	s := enrich(t, &fake{objs: objs}, "pod-not-ready", "web")
	if s.Target.Labels[LabelBlocked] != "0" || strings.Contains(s.Annotations[AnnotationState], "blocked [pod status]") {
		t.Fatalf("unschedulable pod counted as blocked: %v", s.Target.Labels)
	}
}

func TestEventClass(t *testing.T) {
	for _, tc := range []struct{ reason, msg, want string }{
		{"FailedMount", "", BlockMount}, {"FailedAttachVolume", "", BlockMount},
		{"FailedCreatePodSandBox", "", BlockSandbox}, {"Failed", "Failed to pull image x", BlockImagePull},
		{"Failed", "Error: container create failed", ""}, {"BackOff", "Back-off pulling image x", BlockImagePull},
		{"BackOff", "Back-off restarting failed container", BlockCrashLoop}, {"Unhealthy", "", ""},
	} {
		if got := eventClass(tc.reason, tc.msg); got != tc.want {
			t.Errorf("%s %q: %q want %q", tc.reason, tc.msg, got, tc.want)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestWithoutBlockedLeavesTheEvidenceOut(t *testing.T) {
	objs := healthy()
	pending(objs, "web-5d8f9c7b4-bbbbb", waitingStatus("web", "ContainerCreating", ""))
	f := &fake{objs: objs, events: []map[string]any{
		podEvent("web-5d8f9c7b4-bbbbb", "FailedMount", `configmap "web-config" not found`, 14, -time.Minute)}}
	p := &Provider{Get: f, WithoutBlocked: true, Now: func() time.Time { return t0 }}
	s := contract.Symptom{Kind: "pod-not-ready", StartsAt: t0.Add(-5 * time.Minute),
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web"}}
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Target.Labels[LabelBlocked] != "0" || strings.Contains(s.Annotations[AnnotationState], "FailedMount") {
		t.Errorf("blocked evidence must be left out: %v\n%s", s.Target.Labels, s.Annotations[AnnotationState])
	}
}
