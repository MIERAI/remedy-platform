package kubestate

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

var t0 = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

func ts(d time.Duration) string { return t0.Add(d).Format(time.RFC3339) }

// a small namespace: web → api (Service api) → postgres, all healthy, changed long ago
func healthy() map[string][]map[string]any {
	dep := func(name string, replicas int, ports []map[string]any) map[string]any {
		return map[string]any{"kind": "Deployment", "metadata": map[string]any{"name": name, "creationTimestamp": ts(-48 * time.Hour)},
			"spec": map[string]any{"replicas": replicas, "selector": map[string]any{"matchLabels": map[string]any{"app": name}},
				"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"app": name}},
					"spec": map[string]any{"containers": []any{map[string]any{"name": name, "ports": ports}}}}},
			"status": map[string]any{"readyReplicas": replicas}}
	}
	pod := func(app, name string, ports []map[string]any) map[string]any {
		return map[string]any{"kind": "Pod", "metadata": map[string]any{"name": name, "labels": map[string]any{"app": app},
			"ownerReferences": []any{map[string]any{"kind": "ReplicaSet", "name": app + "-5d8f9c7b4"}}},
			"spec": map[string]any{"containers": []any{map[string]any{"name": app, "ports": ports}}},
			"status": map[string]any{"phase": "Running", "conditions": []any{
				map[string]any{"type": "PodScheduled", "status": "True"}, map[string]any{"type": "Initialized", "status": "True"},
				map[string]any{"type": "Ready", "status": "True"}}}}
	}
	svc := func(name string, port int, target any) map[string]any {
		return map[string]any{"kind": "Service", "metadata": map[string]any{"name": name, "creationTimestamp": ts(-48 * time.Hour)},
			"spec": map[string]any{"type": "ClusterIP", "selector": map[string]any{"app": name},
				"ports": []any{map[string]any{"name": "http", "port": port, "targetPort": target}}}}
	}
	slice := func(name string, n int) map[string]any {
		eps := []any{}
		for i := 0; i < n; i++ {
			eps = append(eps, map[string]any{"conditions": map[string]any{"ready": true}})
		}
		return map[string]any{"kind": "EndpointSlice", "metadata": map[string]any{"name": name + "-abcde",
			"labels": map[string]any{"kubernetes.io/service-name": name}}, "endpoints": eps}
	}
	apiPorts := []map[string]any{{"name": "http", "containerPort": 8080}, {"name": "metrics", "containerPort": 9090}}
	webPorts := []map[string]any{{"name": "http", "containerPort": 8080}}
	pgPorts := []map[string]any{{"name": "pg", "containerPort": 5432}}
	return map[string][]map[string]any{"items": {
		dep("web", 2, webPorts), dep("api", 2, apiPorts), dep("postgres", 1, pgPorts),
		pod("web", "web-5d8f9c7b4-aaaaa", webPorts), pod("web", "web-5d8f9c7b4-bbbbb", webPorts),
		pod("api", "api-5d8f9c7b4-ccccc", apiPorts), pod("api", "api-5d8f9c7b4-ddddd", apiPorts),
		pod("postgres", "postgres-5d8f9c7b4-eeeee", pgPorts),
		svc("web", 8080, "http"), svc("api", 8080, "http"), svc("postgres", 5432, 5432),
		slice("web", 2), slice("api", 2), slice("postgres", 1),
	}}
}

type fake struct {
	objs   map[string][]map[string]any
	events []map[string]any
	calls  []string
}

func (f *fake) Get(_ context.Context, ns string, kinds ...string) ([]byte, error) {
	f.calls = append(f.calls, ns+" "+strings.Join(kinds, ","))
	if len(kinds) == 1 && kinds[0] == "events" {
		return json.Marshal(map[string]any{"items": f.events})
	}
	return json.Marshal(f.objs)
}

func find(objs map[string][]map[string]any, kind, name string) map[string]any {
	for _, o := range objs["items"] {
		if o["kind"] == kind && o["metadata"].(map[string]any)["name"] == name {
			return o
		}
	}
	panic(kind + " " + name)
}

func enrich(t *testing.T, f *fake, kind, target string) contract.Symptom {
	t.Helper()
	p := &Provider{Get: f, Now: func() time.Time { return t0 }}
	s := contract.Symptom{Kind: kind, StartsAt: t0.Add(-5 * time.Minute),
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: target, Labels: map[string]string{"keep": "1"}}}
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Target.Labels["keep"] != "1" || s.Target.Labels[LabelSeen] != "1" {
		t.Fatalf("labels %v", s.Target.Labels)
	}
	return s
}

func TestHealthyNamespaceAddsNoText(t *testing.T) {
	f := &fake{objs: healthy()}
	s := enrich(t, f, "availability-burn", "web")
	if txt, ok := s.Annotations[AnnotationState]; ok {
		t.Fatalf("healthy namespace got a document:\n%s", txt)
	}
	l := s.Target.Labels
	if l[LabelSvcMisrouted] != "0" || l[LabelUnschedulable] != "0" || l[LabelHPAAtMax] != "0" || l[LabelCreateQuota] != "0" || l[LabelUnschedulableReason] != "none" {
		t.Fatalf("labels %v", l)
	}
	if len(f.calls) != 2 || !strings.HasPrefix(f.calls[0], "shop pods,") || f.calls[1] != "shop events" {
		t.Fatalf("calls %v", f.calls)
	}
}

func unschedulable(objs map[string][]map[string]any, pod, msg string) {
	p := find(objs, "Pod", pod)
	p["status"] = map[string]any{"phase": "Pending", "conditions": []any{
		map[string]any{"type": "PodScheduled", "status": "False", "reason": "Unschedulable", "message": msg}}}
}

func TestUnschedulableReasons(t *testing.T) {
	for _, tc := range []struct {
		msg, want string
		known     string
	}{
		{`0/1 nodes are available: persistentvolumeclaim "data" not found. preemption: 0/1 nodes are available: 1 Preemption is not helpful for scheduling.`, "pvc_missing", "1"},
		{`0/1 nodes are available: 1 node(s) didn't match Pod's node affinity/selector. preemption: …`, "node_selector", "1"},
		{`0/1 nodes are available: 1 node(s) didn't match pod anti-affinity rules. preemption: …`, "pod_affinity", "1"},
		{`0/3 nodes are available: 1 Insufficient cpu, 2 node(s) had untolerated taint {node-role: infra}.`, "insufficient_resources+taint", "1"},
		{`0/1 nodes are available: 1 Insufficient memory.`, "insufficient_resources", "1"},
		{`0/1 nodes are available: something new.`, "other", "0"},
	} {
		objs := healthy()
		unschedulable(objs, "web-5d8f9c7b4-bbbbb", tc.msg)
		s := enrich(t, &fake{objs: objs}, "pod-not-ready", "web")
		l := s.Target.Labels
		if l[LabelUnschedulable] != "1" || l[LabelPending] != "1" || l[LabelUnschedulableReason] != tc.want || l[LabelUnschedulableKnown] != tc.known {
			t.Errorf("%s: labels %v", tc.msg, l)
		}
		if txt := s.Annotations[AnnotationState]; !strings.Contains(txt, "pod web-5d8f9c7b4-bbbbb cannot be scheduled") {
			t.Errorf("text:\n%s", txt)
		}
	}
}

func TestQuotaBlocksCreation(t *testing.T) {
	objs := healthy()
	objs["items"] = append(objs["items"], map[string]any{"kind": "ReplicaSet", "metadata": map[string]any{"name": "api-7c9d8f6b5",
		"creationTimestamp": ts(-3 * time.Minute), "ownerReferences": []any{map[string]any{"kind": "Deployment", "name": "api"}}},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "ReplicaFailure", "status": "True", "reason": "FailedCreate",
			"message": `pods "api-7c9d8f6b5-xk2lp" is forbidden: exceeded quota: team-quota, requested: limits.memory=64Mi, used: limits.memory=576Mi, limited: limits.memory=400Mi`}}}})
	ev := map[string]any{"type": "Warning", "reason": "FailedCreate", "count": 9, "lastTimestamp": ts(-time.Minute),
		"message":        `Error creating: pods "api-7c9d8f6b5-xk2lp" is forbidden: exceeded quota: team-quota`,
		"involvedObject": map[string]any{"kind": "ReplicaSet", "name": "api-7c9d8f6b5"}}
	s := enrich(t, &fake{objs: objs, events: []map[string]any{ev}}, "rollout-stuck", "api")
	l := s.Target.Labels
	if l[LabelCreateFailed] != "quota" || l[LabelCreateQuota] != "1" {
		t.Fatalf("labels %v", l)
	}
	txt := s.Annotations[AnnotationState]
	if !strings.Contains(txt, "pods cannot be created [quota]") || !strings.Contains(txt, "event: ReplicaSet FailedCreate") || !strings.Contains(txt, "×9") {
		t.Fatalf("text:\n%s", txt)
	}
}

func TestInitContainers(t *testing.T) {
	objs := healthy()
	p := find(objs, "Pod", "api-5d8f9c7b4-ddddd")
	p["spec"].(map[string]any)["initContainers"] = []any{map[string]any{"name": "wait", "command": []string{"sh", "-c", "until nc -z postgres 5432; do sleep 2; done"}}}
	p["status"] = map[string]any{"phase": "Pending", "conditions": []any{map[string]any{"type": "PodScheduled", "status": "True"},
		map[string]any{"type": "Initialized", "status": "False"}},
		"initContainerStatuses": []any{map[string]any{"name": "wait", "state": map[string]any{"running": map[string]any{"startedAt": ts(-6 * time.Minute)}}}}}
	s := enrich(t, &fake{objs: objs}, "pod-not-ready", "api")
	if s.Target.Labels[LabelInitBlocked] != "1" {
		t.Fatalf("labels %v", s.Target.Labels)
	}
	if txt := s.Annotations[AnnotationState]; !strings.Contains(txt, "init container wait running for 6m0s") || !strings.Contains(txt, "until nc -z postgres 5432") {
		t.Fatalf("text:\n%s", txt)
	}
	// crash-looping, with a credential in its command: redacted
	p["spec"].(map[string]any)["initContainers"] = []any{map[string]any{"name": "migrate", "command": []string{"migrate", "--url", "postgres://app:hunter2@db/app", "password=hunter2"}}}
	p["status"].(map[string]any)["initContainerStatuses"] = []any{map[string]any{"name": "migrate", "restartCount": 4,
		"state":     map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}},
		"lastState": map[string]any{"terminated": map[string]any{"exitCode": 1, "reason": "Error"}}}}
	s = enrich(t, &fake{objs: objs}, "pod-not-ready", "api")
	txt := s.Annotations[AnnotationState]
	if !strings.Contains(txt, "waiting: CrashLoopBackOff, 4 restarts, last exit code 1") || strings.Contains(txt, "hunter2") {
		t.Fatalf("text:\n%s", txt)
	}
}

func TestServiceSelectorMismatch(t *testing.T) {
	objs := healthy()
	svc := find(objs, "Service", "api")
	svc["spec"].(map[string]any)["selector"] = map[string]any{"app": "api-v2"}
	svc["metadata"].(map[string]any)["managedFields"] = []any{map[string]any{"manager": "kubectl-client-side-apply", "time": ts(-8 * time.Minute)}}
	find(objs, "EndpointSlice", "api-abcde")["endpoints"] = []any{}
	s := enrich(t, &fake{objs: objs}, "availability-burn", "web") // the caller's symptom
	l := s.Target.Labels
	if l[LabelSvcMisrouted] != "1" || l[LabelSvcMisroutedNames] != "api" {
		t.Fatalf("labels %v", l)
	}
	txt := s.Annotations[AnnotationState]
	if !strings.Contains(txt, "Service api [selector_mismatch]: selector app=api-v2 matches no pod, while Deployment api (same name) has 2 Ready pods labeled app=api") ||
		!strings.Contains(txt, "changed at 2026-12-03T09:52:00Z") {
		t.Fatalf("text:\n%s", txt)
	}
	// the same broken Service, changed long before the symptom: a fact for the text, not for the rule
	svc["metadata"].(map[string]any)["managedFields"] = []any{map[string]any{"time": ts(-30 * time.Hour)}}
	s = enrich(t, &fake{objs: objs}, "availability-burn", "web")
	if s.Target.Labels[LabelSvcMisrouted] != "0" || !strings.Contains(s.Annotations[AnnotationState], "[selector_mismatch]") {
		t.Fatalf("old change: %v\n%s", s.Target.Labels, s.Annotations[AnnotationState])
	}
}

func TestServiceTargetPort(t *testing.T) {
	for _, tc := range []struct {
		target any
		want   string // "" = no problem
	}{
		{"http", ""},
		{8080, ""},
		{9090, `port http (8080) targets 9090, the pods' port "metrics"; the pods' port "http" is 8080`},
		{7000, "port http (8080) targets 7000, which no selected container declares (they declare http 8080, metrics 9090)"},
		{"grpc", `targets the named port "grpc", which no selected container declares`},
	} {
		// a numeric targetPort that only disagrees with the DECLARED container ports while the endpoints are Ready is
		// suspect, not misrouted: declared ports are documentation (an external benchmark's chart had 8080 vs a declared
		// 8081 and worked); the rule needs traffic evidence for it
		suspect := tc.target == 9090 || tc.target == 7000
		objs := healthy()
		svc := find(objs, "Service", "api")
		svc["spec"].(map[string]any)["ports"].([]any)[0].(map[string]any)["targetPort"] = tc.target
		svc["metadata"].(map[string]any)["managedFields"] = []any{map[string]any{"manager": "kubectl-patch", "time": ts(-6 * time.Minute)}}
		s := enrich(t, &fake{objs: objs}, "availability-burn", "web")
		txt := s.Annotations[AnnotationState]
		if tc.want == "" {
			if txt != "" || s.Target.Labels[LabelSvcMisrouted] != "0" {
				t.Errorf("%v: unexpected\n%s", tc.target, txt)
			}
			continue
		}
		if suspect {
			if !strings.Contains(txt, "[port_suspect]") || !strings.Contains(txt, tc.want) || s.Target.Labels[LabelSvcMisrouted] != "0" ||
				s.Target.Labels[LabelSvcPortSuspect] != "1" || s.Target.Labels[LabelSvcPortSuspectName] != "api" {
				t.Errorf("%v: labels %v\n%s", tc.target, s.Target.Labels, txt)
			}
			continue
		}
		if !strings.Contains(txt, "[port_mismatch]") || !strings.Contains(txt, tc.want) || s.Target.Labels[LabelSvcMisrouted] != "1" {
			t.Errorf("%v: labels %v\n%s", tc.target, s.Target.Labels, txt)
		}
	}
}

func TestBackendScaledToZeroIsNotMisrouted(t *testing.T) {
	objs := healthy()
	dep := find(objs, "Deployment", "postgres")
	dep["spec"].(map[string]any)["replicas"] = 0
	dep["status"] = map[string]any{"readyReplicas": 0}
	var items []map[string]any
	for _, o := range objs["items"] {
		if o["kind"] != "Pod" || !strings.HasPrefix(o["metadata"].(map[string]any)["name"].(string), "postgres-") {
			items = append(items, o)
		}
	}
	objs["items"] = items
	find(objs, "EndpointSlice", "postgres-abcde")["endpoints"] = []any{}
	s := enrich(t, &fake{objs: objs}, "availability-burn", "web")
	if s.Target.Labels[LabelSvcMisrouted] != "0" {
		t.Fatalf("labels %v", s.Target.Labels)
	}
	if txt := s.Annotations[AnnotationState]; !strings.Contains(txt, "Service postgres [backend_scaled_to_zero]: no endpoints: Deployment postgres (same name) is scaled to 0 replicas") {
		t.Fatalf("text:\n%s", txt)
	}
}

func TestHPAAtMax(t *testing.T) {
	for _, tc := range []struct {
		cur, desired int
		limited      string
		want         string
	}{
		{1, 3, "TooManyReplicas", "1"},
		{1, 1, "", "0"}, // at max but content: no fact
		{1, 1, "TooManyReplicas", "1"},
		{2, 3, "", "0"}, // below max
	} {
		objs := healthy()
		h := map[string]any{"kind": "HorizontalPodAutoscaler", "metadata": map[string]any{"name": "web"},
			"spec":   map[string]any{"scaleTargetRef": map[string]any{"kind": "Deployment", "name": "web"}, "minReplicas": 1, "maxReplicas": 1},
			"status": map[string]any{"currentReplicas": tc.cur, "desiredReplicas": tc.desired}}
		if tc.limited != "" {
			h["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "ScalingLimited", "status": "True", "reason": tc.limited}}
		}
		if tc.cur == 2 {
			h["spec"].(map[string]any)["maxReplicas"] = 4
		}
		objs["items"] = append(objs["items"], h)
		s := enrich(t, &fake{objs: objs}, "cpu-throttling", "web")
		if s.Target.Labels[LabelHPAAtMax] != tc.want || s.Target.Labels[LabelHPA] != "web" {
			t.Errorf("%+v: labels %v", tc, s.Target.Labels)
		}
		if got := strings.Contains(s.Annotations[AnnotationState], "at its maxReplicas"); got != (tc.want == "1") {
			t.Errorf("%+v: text:\n%s", tc, s.Annotations[AnnotationState])
		}
	}
}

func TestNetworkPolicyAndDNS(t *testing.T) {
	objs := healthy()
	objs["items"] = append(objs["items"], map[string]any{"kind": "NetworkPolicy", "metadata": map[string]any{"name": "pg-in", "creationTimestamp": ts(-4 * time.Minute)},
		"spec": map[string]any{"podSelector": map[string]any{"matchLabels": map[string]any{"app": "postgres"}}, "policyTypes": []string{"Ingress"},
			"ingress": []any{map[string]any{"from": []any{map[string]any{"podSelector": map[string]any{"matchLabels": map[string]any{"app": "reporting"}}}}}}}},
		map[string]any{"kind": "NetworkPolicy", "metadata": map[string]any{"name": "old", "creationTimestamp": ts(-30 * time.Hour)},
			"spec": map[string]any{"podSelector": map[string]any{}, "policyTypes": []string{"Ingress"}}})
	s := enrich(t, &fake{objs: objs}, "availability-burn", "web")
	txt := s.Annotations[AnnotationState]
	if !strings.Contains(txt, "NetworkPolicy pg-in") || !strings.Contains(txt, "selects postgres") ||
		!strings.Contains(txt, "NOT allowed in (unless another policy allows them): api, web") || strings.Contains(txt, "NetworkPolicy old") {
		t.Fatalf("text:\n%s", txt)
	}

	objs = healthy()
	tpl := find(objs, "Deployment", "web")["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	tpl["dnsPolicy"], tpl["dnsConfig"] = "None", map[string]any{"nameservers": []string{"192.0.2.1"}}
	s = enrich(t, &fake{objs: objs}, "availability-burn", "web")
	if txt := s.Annotations[AnnotationState]; !strings.Contains(txt, "dnsPolicy None: the pods' resolv.conf has only the nameservers of dnsConfig [192.0.2.1]") {
		t.Fatalf("text:\n%s", txt)
	}
}

func TestConfigErrorAndPodTarget(t *testing.T) {
	objs := healthy()
	p := find(objs, "Pod", "web-5d8f9c7b4-aaaaa")
	p["status"] = map[string]any{"phase": "Pending", "conditions": []any{map[string]any{"type": "PodScheduled", "status": "True"}, map[string]any{"type": "Initialized", "status": "True"}},
		"containerStatuses": []any{map[string]any{"name": "web", "state": map[string]any{"waiting": map[string]any{"reason": "CreateContainerConfigError", "message": `secret "db" not found`}}}}}
	objs["items"] = append(objs["items"], map[string]any{"kind": "ReplicaSet", "metadata": map[string]any{"name": "web-5d8f9c7b4",
		"ownerReferences": []any{map[string]any{"kind": "Deployment", "name": "web"}}}})
	// the target given as a pod name resolves to its Deployment
	s := enrich(t, &fake{objs: objs}, "pod-not-ready", "web-5d8f9c7b4-aaaaa")
	if txt := s.Annotations[AnnotationState]; !strings.Contains(txt, "Target Deployment web") || !strings.Contains(txt, `CreateContainerConfigError: secret "db" not found`) {
		t.Fatalf("text:\n%s", txt)
	}
}

func TestKubectlArgs(t *testing.T) {
	if _, err := (Kubectl{}).Get(context.Background(), "shop", "pods"); err == nil {
		t.Fatal("no kubeconfig: want an error")
	}
	k := Kubectl{Bin: "echo", Kubeconfig: "/k", Context: "c", Timeout: 3 * time.Second}
	out, err := k.Get(context.Background(), "shop", "pods", "services")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != "--kubeconfig /k --context c --request-timeout 3s -n shop get pods,services -o json --show-managed-fields" {
		t.Fatalf("args %q", got)
	}
	for _, bad := range []string{"pods;rm", "Pods", "-A"} {
		if _, err := k.Get(context.Background(), "shop", bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := k.Get(context.Background(), "-A", "pods"); err == nil {
		t.Error("namespace -A accepted")
	}
}

func TestClassify(t *testing.T) {
	if got := fmt.Sprint(Classify(`pod has unbound immediate PersistentVolumeClaims`)); got != "[pvc_unbound]" {
		t.Error(got)
	}
	if got := CreateClass(`pods "x" is forbidden: violates PodSecurity "restricted:latest"`); got != "admission" {
		t.Error(got)
	}
}

// Why containers terminated reaches the diagnoser: a main container restarted after terminating (reason, exit code,
// message summary, folded over pods) and an init container that failed (with its message), redacted.
func TestTerminatedContainers(t *testing.T) {
	objs := healthy()
	for _, n := range []string{"api-5d8f9c7b4-ccccc", "api-5d8f9c7b4-ddddd"} {
		st := find(objs, "Pod", n)["status"].(map[string]any)
		st["containerStatuses"] = []any{map[string]any{"name": "api", "ready": true, "restartCount": 3,
			"state": map[string]any{"running": map[string]any{"startedAt": ts(-2 * time.Minute)}},
			"lastState": map[string]any{"terminated": map[string]any{"exitCode": 137, "reason": "OOMKilled",
				"message": "heap grew past limit\n  token=s3cr3t-value", "finishedAt": ts(-3 * time.Minute)}}}}
	}
	s := enrich(t, &fake{objs: objs}, "availability-burn", "api")
	txt := s.Annotations[AnnotationState]
	if !strings.Contains(txt, "container api last terminated: OOMKilled (exit code 137): heap grew past limit") ||
		!strings.Contains(txt, "2 pod(s) (e.g. api-5d8f9c7b4-ccccc), up to 3 restarts") || strings.Contains(txt, "s3cr3t") ||
		strings.Count(txt, "last terminated") != 1 {
		t.Fatalf("text:\n%s", txt)
	}
	// init container terminated non-zero: its message is shown too
	p := find(objs, "Pod", "api-5d8f9c7b4-ddddd")
	p["spec"].(map[string]any)["initContainers"] = []any{map[string]any{"name": "migrate", "command": []string{"migrate", "up"}}}
	p["status"] = map[string]any{"phase": "Pending", "conditions": []any{map[string]any{"type": "PodScheduled", "status": "True"},
		map[string]any{"type": "Initialized", "status": "False"}},
		"initContainerStatuses": []any{map[string]any{"name": "migrate", "restartCount": 2,
			"state": map[string]any{"terminated": map[string]any{"exitCode": 2, "reason": "Error", "message": "relation \"orders\" already exists"}}}}}
	txt = enrich(t, &fake{objs: objs}, "pod-not-ready", "api").Annotations[AnnotationState]
	if !strings.Contains(txt, `init container migrate exited 2 (Error): relation "orders" already exists, 2 restarts`) {
		t.Fatalf("text:\n%s", txt)
	}
}

// Negative: terminations before the lookback, clean exits (Completed) and terminations without a restart add nothing.
func TestTerminatedContainersQuiet(t *testing.T) {
	objs := healthy()
	set := func(pod string, restarts int, reason string, code int, at time.Duration) {
		find(objs, "Pod", pod)["status"].(map[string]any)["containerStatuses"] = []any{map[string]any{"name": "api", "ready": true,
			"restartCount": restarts, "state": map[string]any{"running": map[string]any{"startedAt": ts(-time.Minute)}},
			"lastState": map[string]any{"terminated": map[string]any{"exitCode": code, "reason": reason, "finishedAt": ts(at)}}}}
	}
	set("api-5d8f9c7b4-ccccc", 1, "OOMKilled", 137, -30*time.Hour) // long ago
	set("api-5d8f9c7b4-ddddd", 1, "Completed", 0, -3*time.Minute)  // clean exit
	set("web-5d8f9c7b4-aaaaa", 0, "Error", 1, -3*time.Minute)      // no restart
	if txt := enrich(t, &fake{objs: objs}, "availability-burn", "api").Annotations[AnnotationState]; txt != "" {
		t.Fatalf("unexpected text:\n%s", txt)
	}
}

// A workload with a broken resolver configuration stays Ready; the symptom shows on its caller. Its DNS facts reach
// the caller's k8s_state document (with the evidence query); the cluster default adds nothing.
func TestDNSIssueOfAnotherWorkload(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(tpl map[string]any)
		want string
	}{
		{"default policy", func(tpl map[string]any) { tpl["dnsPolicy"] = "Default" }, "dnsPolicy Default: the pods use the node's resolv.conf"},
		{"host network", func(tpl map[string]any) { tpl["hostNetwork"] = true }, "hostNetwork with dnsPolicy ClusterFirst"},
		{"custom ndots", func(tpl map[string]any) {
			tpl["dnsConfig"] = map[string]any{"nameservers": []string{"192.0.2.53"}, "options": []any{map[string]any{"name": "ndots", "value": "0"}}}
		}, "custom dnsConfig (nameservers [192.0.2.53], option ndots:0)"},
		{"cluster default", func(tpl map[string]any) { tpl["dnsPolicy"] = "ClusterFirst" }, ""},
	} {
		objs := healthy()
		tc.set(find(objs, "Deployment", "api")["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any))
		txt := enrich(t, &fake{objs: objs}, "availability-burn", "web").Annotations[AnnotationState] // the caller's symptom
		if tc.want == "" {
			if txt != "" {
				t.Errorf("%s: unexpected text:\n%s", tc.name, txt)
			}
			continue
		}
		if !strings.Contains(txt, "Deployment api") || !strings.Contains(txt, tc.want) || !strings.Contains(txt, "coredns_dns_responses_total") {
			t.Errorf("%s: text:\n%s", tc.name, txt)
		}
	}
}
