package diffdx

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseProbe(t *testing.T) {
	for in, want := range map[string]Probe{
		"http-get http://:5050/healthz delay=5s timeout=1s period=10s #success=1 #failure=3": {Type: "http-get", Port: 5050, Path: "/healthz", Delay: 5, Timeout: 1, Period: 10, Success: 1, Failure: 3},
		"grpc <pod>:9555  delay=0s timeout=1s period=5s #success=1 #failure=3":               {Type: "grpc", Port: 9555, Timeout: 1, Period: 5, Success: 1, Failure: 3},
		"tcp-socket :6379 delay=5s timeout=1s period=5s #success=1 #failure=3":               {Type: "tcp-socket", Port: 6379, Delay: 5, Timeout: 1, Period: 5, Success: 1, Failure: 3},
	} {
		if got := ParseProbe(in); got == nil || *got != want {
			t.Errorf("%q: %+v", in, got)
		}
	}
	if ParseProbe("<none>") != nil {
		t.Error("none parsed")
	}
}

const describeCrashPod = `Name:             web-7f88d56cf6-zjb4s
Namespace:        ns
Node:             w2/10.0.0.2
Labels:           app=web
Status:           Running
Containers:
  server:
    Image:          r/web:1
    Port:           5050/TCP
    Host Port:      0/TCP
    State:          Running
    Last State:     Terminated
      Reason:       Error
      Exit Code:    2
    Ready:          False
    Restart Count:  3
    Liveness:   http-get http://:5050/ delay=5s timeout=1s period=10s #success=1 #failure=3
    Readiness:  grpc <pod>:5050  delay=5s timeout=1s period=10s #success=1 #failure=3
    Environment:
      PORT:       5050
      CART_ADDR:  cart:7070
    Mounts:
      /data from data (rw)
      /var/run/secrets/kubernetes.io/serviceaccount from kube-api-access-x (ro)
Conditions:
  Type   Status
Node-Selectors:              disk=ssd
                             zone=a
Tolerations:                 <none>
Events:
  Type     Reason     Age   From     Message
  ----     ------     ----  ----     -------
  Warning  Unhealthy  10s   kubelet  Liveness probe failed: malformed HTTP response
`

func TestDescribePod(t *testing.T) {
	var p Pod
	DescribePod(&p, describeCrashPod)
	if p.Node != "w2" || p.LastReason != "Error" || p.ExitCode != 2 || len(p.Ports) != 1 || p.Ports[0] != (Port{5050, "TCP"}) {
		t.Fatalf("%+v", p)
	}
	if p.Liveness == nil || p.Liveness.Type != "http-get" || p.Readiness == nil || p.Readiness.Type != "grpc" {
		t.Fatalf("probes %+v %+v", p.Liveness, p.Readiness)
	}
	if !reflect.DeepEqual(p.NodeSelector, map[string]string{"disk": "ssd", "zone": "a"}) || p.Env["CART_ADDR"] != "cart:7070" || !reflect.DeepEqual(p.Mounts, []string{"data"}) {
		t.Fatalf("selector %v env %v mounts %v", p.NodeSelector, p.Env, p.Mounts)
	}
}

func TestSchedFragments(t *testing.T) {
	fr := SchedFragments("0/4 nodes are available: 1 node(s) had untolerated taint {node-role.kubernetes.io/control-plane: }, 1 node(s) had untolerated taint {node.kubernetes.io/unreachable: }, 2 Insufficient memory. preemption: 0/4 nodes are available: 4 Preemption is not helpful for scheduling.")
	if len(fr) != 3 {
		t.Fatalf("%+v", fr)
	}
	if !fr[0].Background || fr[0].Class != "taint" || !fr[1].NodeFault || fr[2].Class != "insufficient_memory" || fr[2].Count != 2 {
		t.Fatalf("%+v", fr)
	}
}

func TestParseRefusal(t *testing.T) {
	r := ParseRefusal("web", `pods "web-1" is forbidden: exceeded quota: compute, requested: limits.cpu=500m,requests.cpu=200m, used: requests.cpu=2, limited: requests.cpu=2`)
	if r.Quota != "compute" || !reflect.DeepEqual(r.Exceeded, []string{"limits.cpu", "requests.cpu"}) {
		t.Fatalf("%+v", r)
	}
	r = ParseRefusal("web", `error looking up service account ns/web-sa: serviceaccount "web-sa" not found`)
	if r.Account != "web-sa" || r.Quota != "" {
		t.Fatalf("%+v", r)
	}
}

func TestQuantityAndNear(t *testing.T) {
	if !quantityGE("3Gi", "3072Mi") || quantityGE("3000Mi", "3Gi") || !quantityGE("10", "10") || !quantityGE("2", "1500m") {
		t.Fatal("quantity")
	}
	if !near("redis-cart-invalid", "redis-cart") || !near("cartservic", "cartservice") || near("shoppingassistantservice", "cartservice") {
		t.Fatal("near")
	}
	if WorkloadOfPod("web-6d4cf56db6-abcde") != "web" || WorkloadOfPod("db-0") != "db" || WorkloadOfReplicaSet("web-6d4cf56db6") != "web" {
		t.Fatal("workload of")
	}
}

func TestSingleMisses(t *testing.T) {
	cls := ""
	spec := &claimSpec{AccessModes: []string{"ReadWriteMany"}, Storage: "1Gi", Class: &cls}
	vols := []Volume{{Name: "pv", Capacity: "1Gi", AccessModes: "RWO", Status: "Available"}}
	if got := singleMisses("ns", "data", spec, vols, nil); !reflect.DeepEqual(got, []string{"access"}) {
		t.Fatalf("access: %v", got)
	}
	spec = &claimSpec{AccessModes: []string{"ReadWriteOnce"}, Storage: "10Gi", Class: &cls}
	if got := singleMisses("ns", "data", spec, vols, nil); !reflect.DeepEqual(got, []string{"capacity"}) {
		t.Fatalf("capacity: %v", got)
	}
	spec = &claimSpec{AccessModes: []string{"ReadWriteMany"}, Storage: "10Gi", Class: &cls}
	if got := singleMisses("ns", "data", spec, vols, nil); len(got) != 0 {
		t.Fatalf("two misses is not a single miss: %v", got)
	}
	spec = &claimSpec{AccessModes: []string{"ReadWriteOnce"}, Storage: "1Gi", Class: &cls}
	vols[0].Status, vols[0].Claim = "Bound", "ns/other"
	if got := singleMisses("ns", "data", spec, vols, nil); !reflect.DeepEqual(got, []string{"bound"}) {
		t.Fatalf("bound: %v", got)
	}
}

// fakeKubectl: canned kubectl outputs.
type fakeKubectl struct {
	get      map[string]string // kind[+wide|+labels]
	describe map[string]string // kind/name
	manifest map[string]string
	comp     map[string]string // node/component
}

func (f fakeKubectl) Get(kind string, wide, labels bool) string {
	k := kind
	if wide {
		k += "+wide"
	}
	if labels {
		k += "+labels"
	}
	if v, ok := f.get[k]; ok {
		return v
	}
	return f.get[kind]
}
func (f fakeKubectl) Describe(kind, name string) string { return f.describe[kind+"/"+name] }
func (f fakeKubectl) Manifest(app string) string        { return f.manifest[app] }
func (f fakeKubectl) Component(node, c string) string   { return f.comp[node+"/"+c] }

func TestCollectAndConclude(t *testing.T) {
	k := fakeKubectl{
		get: map[string]string{
			"deployments": "NAME   READY   UP-TO-DATE   AVAILABLE   AGE\nweb    0/2     2            0           1m\n",
			"nodes+labels": "NAME   STATUS                     ROLES           AGE   VERSION   LABELS\n" +
				"cp     Ready,SchedulingDisabled   control-plane   9d    v1.31     kubernetes.io/hostname=cp\n" +
				"w1     Ready                      node            9d    v1.31     kubernetes.io/hostname=w1\n",
			"pods":        "NAME                  READY   STATUS    RESTARTS   AGE\nweb-6d4cf56db6-abcde   0/1     Pending   0          1m\n",
			"pods+labels": "NAME                  READY   STATUS    RESTARTS   AGE   LABELS\nweb-6d4cf56db6-abcde   0/1     Pending   0          1m    app=web\n",
		},
		describe: map[string]string{
			"pods/web-6d4cf56db6-abcde": "Name:  web-6d4cf56db6-abcde\nNode:  <none>\nStatus:  Pending\nNode-Selectors:  disk=ssd\nEvents:\n" +
				"  Type     Reason            Age   From               Message\n  ----     ------            ----  ----               -------\n" +
				"  Warning  FailedScheduling  10s   default-scheduler  0/2 nodes are available: 1 node(s) were unschedulable, 1 node(s) didn't match Pod's node affinity/selector. preemption: x\n",
		},
		comp: map[string]string{"w1/kubelet": "Active: active (running) since x", "cp/kube-scheduler": "Active: active (running)"},
	}
	f := Collect(k, "ns", Limits{})
	if len(f.Pods) != 1 || f.Pods[0].Workload != "web" || len(f.Sched) != 2 || len(f.Components) != 2 {
		t.Fatalf("%+v", f)
	}
	res := builtinSet(t).Evaluate(f)
	if res.Conclusion == nil || res.Conclusion.Candidate != "node_selector_mismatch" || res.Conclusion.Culprit != "Deployment/ns/web" {
		t.Fatalf("%+v", res)
	}
	// the same with a component down: the node tree names it, the scheduling tree stands back
	k.comp["w1/kubelet"] = "Active: inactive (dead)"
	res = builtinSet(t).Evaluate(Collect(k, "ns", Limits{}))
	if res.Conclusion == nil || res.Conclusion.Candidate != "kubelet_down" || !strings.Contains(strings.Join(res.Reasons, " "), "node →") {
		t.Fatalf("%+v", res)
	}
}
