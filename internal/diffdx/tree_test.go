package diffdx

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

func builtinSet(t *testing.T) *Set {
	t.Helper()
	s, err := LoadBuiltin()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func workers(n int) []Node {
	out := []Node{{Name: "cp", Ready: true, Unschedulable: true, ControlPlane: true, Labels: map[string]string{"role": "cp"}}}
	for i := 1; i <= n; i++ {
		name := "w" + string(rune('0'+i))
		out = append(out, Node{Name: name, Ready: true, Labels: map[string]string{"kubernetes.io/hostname": name}})
	}
	return out
}

func sched(wl, msg string) []SchedReason {
	var out []SchedReason
	for _, r := range SchedFragments(msg) {
		r.Workload = wl
		out = append(out, r)
	}
	return out
}

// cordonBackground: what Collect does with a cordon that only covers control-plane nodes.
func cordonBackground(f Facts) Facts {
	cw := 0
	for _, n := range f.Nodes {
		if n.Unschedulable && !n.ControlPlane {
			cw++
		}
	}
	for i := range f.Sched {
		if f.Sched[i].Class == "node_unschedulable" && cw == 0 {
			f.Sched[i].Background = true
		}
	}
	return f
}

func TestTreesTable(t *testing.T) {
	set := builtinSet(t)
	pullEv := func(wl, msg string) Event {
		return Event{Kind: "Pod", Name: wl + "-abc12-xyz12", Workload: wl, Reason: "Failed", Message: "Failed to pull image \"r/x:1\": " + msg}
	}
	grpc := func(port, period, failure int) *Probe {
		return &Probe{Type: "grpc", Port: port, Delay: 5, Timeout: 1, Period: period, Success: 1, Failure: failure}
	}
	for name, tc := range map[string]struct {
		f    Facts
		want string // "<tree>/<candidate> <culprit>" or "" = abstain
	}{
		// ---- abstain: nothing seen, or only what every incident shows ----
		"empty":                  {Facts{Namespace: "ns"}, ""},
		"only connection errors": {Facts{Namespace: "ns", Signals: []string{"connection_errors"}, Texts: []Text{{From: "web", Text: "connection refused"}}}, ""},
		// ---- node ----
		"kubelet down": {Facts{Namespace: "ns", Components: []Component{{Node: "w1", Name: "kubelet"}, {Node: "w2", Name: "kubelet", Running: true}}},
			"node/kubelet_down Node/-/w1"},
		"two kinds down abstain":            {Facts{Namespace: "ns", Components: []Component{{Node: "w1", Name: "kubelet"}, {Node: "w1", Name: "containerd"}}}, ""},
		"kubelet down on two nodes abstain": {Facts{Namespace: "ns", Components: []Component{{Node: "w1", Name: "kubelet"}, {Node: "w2", Name: "kubelet"}}}, ""},
		// ---- image ----
		"registry dns":          {Facts{Namespace: "ns", Events: []Event{pullEv("web", "dial tcp: lookup reg.example on 10.0.0.10:53: no such host")}}, "image/registry_dns_failure Deployment/ns/web"},
		"pull auth":             {Facts{Namespace: "ns", Events: []Event{pullEv("web", "failed to authorize: failed to fetch anonymous token: 403 Forbidden")}}, "image/pull_credentials_missing Deployment/ns/web"},
		"not found":             {Facts{Namespace: "ns", Events: []Event{pullEv("web", "rpc error: code = NotFound desc = failed to pull and unpack image")}}, "image/wrong_image_reference Deployment/ns/web"},
		"bare 403 abstain":      {Facts{Namespace: "ns", Events: []Event{pullEv("web", "unexpected status from HEAD request to https://mirror/v2/x/manifests/y: 403 Forbidden")}}, ""},
		"two workloads abstain": {Facts{Namespace: "ns", Events: []Event{pullEv("web", "code = NotFound"), pullEv("api", "code = NotFound")}}, ""},
		// ---- admission ----
		"cpu quota": {Facts{Namespace: "ns", Refusals: []Refusal{ParseRefusal("web", `pods "web-1" is forbidden: exceeded quota: q, requested: requests.cpu=1, used: requests.cpu=2, limited: requests.cpu=2`)}},
			"admission/quota_cpu Namespace/-/ns"},
		"pod quota": {Facts{Namespace: "ns", Refusals: []Refusal{ParseRefusal("web", `exceeded quota: q, requested: pods=1, used: pods=5, limited: pods=5`)}},
			"admission/quota_pods Namespace/-/ns"},
		"cpu and memory abstain": {Facts{Namespace: "ns", Refusals: []Refusal{ParseRefusal("web", `exceeded quota: q, requested: requests.cpu=1,requests.memory=1Gi, used: x, limited: y`)}}, ""},
		"service account missing": {Facts{Namespace: "ns", Accounts: []string{"default", "web"}, Refusals: []Refusal{ParseRefusal("api", `pods "api-" is forbidden: error looking up service account ns/api-sa: serviceaccount "api-sa" not found`)}},
			"admission/service_account_missing Deployment/ns/api"},
		"service account exists, quota wins": {Facts{Namespace: "ns", Accounts: []string{"default", "web"}, Refusals: []Refusal{
			ParseRefusal("web", `error looking up service account ns/web: serviceaccount "web" not found`),
			ParseRefusal("web", `exceeded quota: q, requested: requests.cpu=1, used: requests.cpu=2, limited: requests.cpu=2`)}},
			"admission/quota_cpu Namespace/-/ns"},
		"service quota": {Facts{Namespace: "ns", Services: []Service{{Name: "cart", Declared: true}}, Quotas: []Quota{{Name: "q", Resource: "services", Used: "5", Hard: "5", Full: true}}},
			"admission/quota_services Namespace/-/ns"},
		"declared service missing without quota abstain": {Facts{Namespace: "ns", Services: []Service{{Name: "cart", Declared: true}}}, ""},
		// ---- scheduling ----
		"selector mismatch": {cordonBackground(Facts{Namespace: "ns", Nodes: workers(3),
			Pods:  []Pod{{Name: "web-1", Workload: "web", Status: "Pending", NodeSelector: map[string]string{"disk": "ssd"}}},
			Sched: sched("web", "0/4 nodes are available: 1 node(s) were unschedulable, 3 node(s) didn't match Pod's node affinity/selector. preemption: ...")}),
			"scheduling/node_selector_mismatch Deployment/ns/web"},
		"affinity by elimination": {cordonBackground(Facts{Namespace: "ns", Nodes: workers(3),
			Pods:  []Pod{{Name: "web-1", Workload: "web", Status: "Pending"}},
			Sched: sched("web", "0/4 nodes are available: 1 node(s) were unschedulable, 3 node(s) didn't match Pod's node affinity/selector.")}),
			"scheduling/node_affinity_mismatch Deployment/ns/web"},
		"cordon of the selected node": {func() Facts {
			n := workers(2)
			n[1].Unschedulable, n[1].Labels["gpu"] = true, "yes"
			return cordonBackground(Facts{Namespace: "ns", Nodes: n,
				Pods:  []Pod{{Name: "web-1", Workload: "web", Status: "Pending", NodeSelector: map[string]string{"gpu": "yes"}}},
				Sched: sched("web", "0/3 nodes are available: 1 node(s) didn't match Pod's node affinity/selector, 2 node(s) were unschedulable.")})
		}(), "scheduling/node_cordoned Deployment/ns/web"},
		"taint first, selector unknown abstain": {cordonBackground(Facts{Namespace: "ns", Nodes: workers(3),
			Pods:  []Pod{{Name: "web-1", Workload: "web", Status: "Pending", NodeSelector: map[string]string{"x": "y"}}},
			Sched: sched("web", "0/4 nodes are available: 1 node(s) had untolerated taint {bad: true}, 1 node(s) were unschedulable, 2 node(s) didn't match Pod's node affinity/selector.")}),
			""},
		"taint on every worker": {func() Facts {
			n := workers(2)
			n[1].Taints, n[2].Taints = []string{"critical=true:NoSchedule"}, []string{"critical=true:NoSchedule"}
			return cordonBackground(Facts{Namespace: "ns", Nodes: n, Pods: []Pod{{Name: "web-1", Workload: "web", Status: "Pending"}},
				Sched: sched("web", "0/3 nodes are available: 1 node(s) were unschedulable, 2 node(s) had untolerated taint {critical: true}.")})
		}(), "scheduling/taint_not_tolerated Deployment/ns/web"},
		"insufficient cpu": {cordonBackground(Facts{Namespace: "ns", Nodes: workers(3), Sched: sched("web", "0/4 nodes are available: 1 node(s) were unschedulable, 3 Insufficient cpu.")}),
			"scheduling/insufficient_cpu Deployment/ns/web"},
		"cpu and memory abstain sched": {cordonBackground(Facts{Namespace: "ns", Nodes: workers(3), Sched: sched("web", "0/4 nodes are available: 2 Insufficient cpu, 2 Insufficient memory.")}), ""},
		"node fault abstain": {func() Facts {
			n := workers(3)
			n[1].Ready = false
			return cordonBackground(Facts{Namespace: "ns", Nodes: n, Sched: sched("web", "0/4 nodes are available: 3 Insufficient cpu.")})
		}(), ""},
		// ---- storage ----
		"claim access mode": {Facts{Namespace: "ns", Claims: []Claim{{Name: "data", Workload: "db", Status: "Pending", Exists: true, SingleMisses: []string{"access"}}}},
			"storage/claim_access_mode Deployment/ns/db"},
		"claim two misses abstain": {Facts{Namespace: "ns", Claims: []Claim{{Name: "data", Workload: "db", Status: "Pending", Exists: true, SingleMisses: []string{"access", "capacity"}}}}, ""},
		"claim class not found": {Facts{Namespace: "ns", Claims: []Claim{{Name: "data", Workload: "db", Status: "Pending", Exists: true, StorageClass: "fast", Events: []string{`ProvisioningFailed: storageclass.storage.k8s.io "fast" not found`}}}},
			"storage/claim_storage_class Deployment/ns/db"},
		// ---- runtime ----
		"liveness port": {Facts{Namespace: "ns", Pods: []Pod{{Name: "web-1", Workload: "web", Status: "Running", Ready: true, Restarts: 2, Ports: []Port{{8080, "TCP"}},
			Liveness: grpc(8081, 10, 3), Readiness: grpc(8080, 10, 3), LivenessFailed: true}}}, "runtime/liveness_port Deployment/ns/web"},
		"liveness protocol": {Facts{Namespace: "ns", Pods: []Pod{{Name: "web-1", Workload: "web", Status: "Running", Ready: true, Restarts: 2, Ports: []Port{{8080, "TCP"}},
			Liveness: &Probe{Type: "http-get", Port: 8080, Path: "/", Delay: 5, Timeout: 1, Period: 10, Failure: 3}, Readiness: grpc(8080, 10, 3), LivenessFailed: true}}}, "runtime/liveness_protocol Deployment/ns/web"},
		"liveness timing": {Facts{Namespace: "ns", Pods: []Pod{{Name: "web-1", Workload: "web", Status: "Running", Restarts: 5, Ports: []Port{{8080, "TCP"}},
			Liveness: grpc(8080, 1, 1), Readiness: grpc(8080, 10, 3), LivenessFailed: true, ReadinessFailed: true}}}, "runtime/liveness_timing Deployment/ns/web"},
		"sidecar-rewritten probe abstain": {Facts{Namespace: "ns", Pods: []Pod{{Name: "web-1", Workload: "web", Status: "Running", Restarts: 2, Ports: []Port{{8080, "TCP"}},
			Liveness: &Probe{Type: "http-get", Port: 15020, Path: "/app-health/web/livez", Period: 10, Failure: 3}, Readiness: &Probe{Type: "http-get", Port: 15020, Path: "/app-health/web/readyz", Period: 10, Failure: 3}, LivenessFailed: true}}}, ""},
		"oom after running abstain": {Facts{Namespace: "ns", Pods: []Pod{{Name: "web-1", Workload: "web", Status: "CrashLoopBackOff", Restarts: 3, LastReason: "OOMKilled", ExitCode: 137}}}, ""},
		"oom at init": {Facts{Namespace: "ns", Events: []Event{{Kind: "Pod", Name: "web-1", Workload: "web", Reason: "FailedCreatePodSandBox", Message: "runc create failed: container init was OOM-killed (memory limit too low?)"}}},
			"runtime/memory_limit_too_low Deployment/ns/web"},
		"readiness port": {Facts{Namespace: "ns", Pods: []Pod{{Name: "web-1", Workload: "web", Status: "Running", Ports: []Port{{8080, "TCP"}},
			Liveness: grpc(8080, 10, 3), Readiness: grpc(9090, 10, 3), ReadinessFailed: true}}}, "runtime/readiness_port Deployment/ns/web"},
		// ---- service ----
		"selector matches no pod": {Facts{Namespace: "ns", Workloads: []Workload{{Kind: "Deployment", Name: "cart", Ready: 1, Desired: 1}},
			Services: []Service{{Name: "cart", Exists: true, NoEndpoints: true, Selector: map[string]string{"app": "cart_svc"}}}}, "service/service_selector_mismatch Service/ns/cart"},
		"no pods at all abstain": {Facts{Namespace: "ns", Workloads: []Workload{{Kind: "Deployment", Name: "cart", Ready: 0, Desired: 1}},
			Services: []Service{{Name: "cart", Exists: true, NoEndpoints: true, Selector: map[string]string{"app": "cart"}}}}, ""},
		"target port": {Facts{Namespace: "ns", Services: []Service{{Name: "cart", Exists: true, SelectsPods: true, Endpoints: []string{"10.0.0.1:7071"},
			Ports: []ServicePort{{Port: 7070, TargetPort: "7071", Protocol: "TCP"}}, PodPorts: []Port{{7070, "TCP"}}}}}, "service/service_target_port Service/ns/cart"},
		"protocol": {Facts{Namespace: "ns", Services: []Service{{Name: "cart", Exists: true, SelectsPods: true, Endpoints: []string{"10.0.0.1:7070"},
			Ports: []ServicePort{{Port: 7070, TargetPort: "7070", Protocol: "UDP"}}, PodPorts: []Port{{7070, "TCP"}}}}}, "service/service_protocol Service/ns/cart"},
		"env address": {Facts{Namespace: "ns", Signals: []string{"connection_errors"}, Addresses: []Address{{Workload: "cart", Var: "REDIS_ADDR", Value: "redis:6380", Host: "redis", Port: 6380, Service: true}}},
			"service/env_address_wrong Deployment/ns/cart"},
		"env address unused abstain": {Facts{Namespace: "ns", Addresses: []Address{{Workload: "cart", Var: "REDIS_ADDR", Value: "redis:6380", Host: "redis", Port: 6380, Service: true}}}, ""},
		// ---- workload ----
		"file writes": {Facts{Namespace: "ns", Anomaly: []Anomaly{{"Service", "web", "RESOURCE_SATURATION [cpu]"}, {"Service", "web", "FILESYSTEM_WRITE_SURGE [fs_write_bytes]"}}},
			"workload/file_write_surge Deployment/ns/web"},
		"cpu throttled not separated": {Facts{Namespace: "ns", Anomaly: []Anomaly{{"Service", "web", "RESOURCE_SATURATION [cpu_cfs]"}}}, ""},
	} {
		res := set.Evaluate(tc.f)
		got := ""
		if c := res.Conclusion; c != nil {
			got = c.Tree + "/" + c.Candidate + " " + c.Culprit
			if res.Confidence != 1 {
				t.Errorf("%s: confidence %v", name, res.Confidence)
			}
		} else if res.Abstain == "" {
			t.Errorf("%s: no conclusion and no abstain reason", name)
		}
		for _, o := range res.Trees {
			if o.Error != "" {
				t.Errorf("%s: tree %s error %s", name, o.Tree, o.Error)
			}
		}
		if got != tc.want {
			t.Errorf("%s: got %q want %q (abstain %q, reasons %v)", name, got, tc.want, res.Abstain, res.Reasons)
		}
	}
}

func TestEvaluateDeterministic(t *testing.T) {
	set := builtinSet(t)
	f := Facts{Namespace: "ns", Components: []Component{{Node: "w1", Name: "kubelet"}}, Anomaly: []Anomaly{{"Service", "web", "RESOURCE_SATURATION [cpu_cfs]"}}}
	a := set.Evaluate(f)
	for i := 0; i < 10; i++ {
		b := set.Evaluate(f)
		if strings.Join(a.Reasons, "|") != strings.Join(b.Reasons, "|") || a.Abstain != b.Abstain {
			t.Fatal("not deterministic")
		}
	}
}

const minimalTree = `version: 1
tree: t%s
candidates:
  - id: a
    category: network_issue
    culprit: 'Obj("Service", "x")'
    cause: {zh: 甲, ja: 甲, en: a}
    evoke: ['%s']
`

func TestSetDisagreementAbstains(t *testing.T) {
	a, err := Parse([]byte(strings.Replace(strings.Replace(minimalTree, "%s", "1", 1), "%s", "true", 1)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse([]byte(strings.Replace(strings.Replace(strings.Replace(minimalTree, "%s", "2", 1), "%s", "true", 1), `"x"`, `"y"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	res := (&Set{Trees: []*Tree{a, b}}).Evaluate(Facts{Namespace: "ns"})
	if res.Conclusion != nil || !strings.Contains(res.Abstain, "disagree") {
		t.Fatalf("%+v", res)
	}
	same := (&Set{Trees: []*Tree{a, a}}).Evaluate(Facts{Namespace: "ns"})
	if same.Conclusion == nil {
		t.Fatalf("agreeing trees: %+v", same)
	}
}

func TestParseErrors(t *testing.T) {
	for name, src := range map[string]string{
		"bad expression": strings.Replace(strings.Replace(minimalTree, "%s", "1", 1), "%s", "NoSuchField > 1", 1),
		"not bool":       strings.Replace(strings.Replace(minimalTree, "%s", "1", 1), "%s", "1 + 1", 1),
		"missing ja":     strings.Replace(strings.Replace(strings.Replace(minimalTree, "%s", "1", 1), "%s", "true", 1), "ja: 甲, ", "", 1),
		"unknown key":    strings.Replace(strings.Replace(minimalTree, "%s", "1", 1), "%s", "true", 1) + "    extra: 1\n",
		"bad act":        strings.Replace(strings.Replace(minimalTree, "%s", "1", 1), "%s", "true", 1) + "    act: fix\n",
		"version":        strings.Replace(strings.Replace(strings.Replace(minimalTree, "%s", "1", 1), "%s", "true", 1), "version: 1", "version: 2", 1),
	} {
		if _, err := Parse([]byte(src)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

func TestStageFromSymptom(t *testing.T) {
	st := &Stage{Trees: builtinSet(t), Vocab: decide.VocabV03}
	s := contract.Symptom{ID: "s1", Target: contract.Target{Kind: "deployment", Namespace: "ns", Name: "web"},
		Annotations: map[string]string{NodeComponentsAnnotation: "node components:\n  NOT RUNNING: kubelet on node w2 — Active: inactive (dead)\n"}}
	d, ok, err := st.Diagnose(context.Background(), s)
	if err != nil || !ok {
		t.Fatalf("ok %v err %v", ok, err)
	}
	if !d.ReportOnly || d.By != "rule" || d.Rule != RulePrefix+"node/kubelet_down" || d.Fix != nil || d.Mitigation != nil {
		t.Fatalf("%+v", d)
	}
	if d.Conclusion.CulpritObject != "Node/-/w2" || d.Conclusion.Where != "node_component" || d.Conclusion.Confidence != 1 || d.Target == nil || d.Target.Name != "w2" {
		t.Fatalf("%+v target %+v", d.Conclusion, d.Target)
	}
	// nothing on the symptom: abstain
	if _, ok, _ := st.Diagnose(context.Background(), contract.Symptom{ID: "s2", Target: contract.Target{Namespace: "ns"}}); ok {
		t.Fatal("concluded on nothing")
	}
	// vocabulary v1: no culprit_object field, where resolved from the category
	st.Vocab = decide.VocabV1
	d, ok, _ = st.Diagnose(context.Background(), s)
	if !ok || d.Conclusion.CulpritObject != "" || d.Conclusion.Where == "node_component" {
		t.Fatalf("v1: %+v", d.Conclusion)
	}
	var nilStage *Stage
	if _, ok, _ := nilStage.Diagnose(context.Background(), s); ok {
		t.Fatal("nil stage concluded")
	}
}

func TestStageFuncAbstainsOnError(t *testing.T) {
	st := &Stage{Trees: builtinSet(t), Collect: func(context.Context, contract.Symptom) (Facts, error) { return Facts{}, context.Canceled }}
	if d, ok := st.Func()(contract.Symptom{ID: "s"}); ok || d.Reason != "收集事实出错: context canceled" {
		t.Fatalf("concluded on an error, or no reason: %v %q", ok, d.Reason)
	}
}

// An abstention says why: no trees, no facts (no tree entered), or how many trees entered and what was left in.
func TestStageAbstainReasons(t *testing.T) {
	var nilStage *Stage
	if d, ok, _ := nilStage.Diagnose(context.Background(), contract.Symptom{}); ok || d.Reason != "没有鉴别树" {
		t.Fatalf("nil stage: %v %q", ok, d.Reason)
	}
	set := builtinSet(t)
	st := &Stage{Trees: set}
	d, ok, _ := st.Diagnose(context.Background(), contract.Symptom{ID: "s", Target: contract.Target{Namespace: "ns"}})
	if want := fmt.Sprintf("没有事实: %d 棵鉴别树一棵也没有进入", len(set.Trees)); ok || d.Reason != want || !reflect.DeepEqual(d, contract.Diagnosis{Reason: want}) {
		t.Fatalf("no facts: %v %+v", ok, d)
	}
	// two trees conclude on different culprits: entered, the disagreement and the trees' own reasons
	res := Result{Abstain: "trees disagree: a/x vs b/y", Reasons: []string{"a → x", "b → y"},
		Trees: []Outcome{{Tree: "a", Entered: true, In: []string{"x"}}, {Tree: "b", Entered: true, In: []string{"y"}}, {Tree: "c"}}}
	if got := abstainReason(res); got != "trees disagree: a/x vs b/y: 进入 2 棵树, 剩 2 个候选; a → x | b → y" {
		t.Fatalf("%q", got)
	}
}
