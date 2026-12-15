package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/domain"
	"github.com/MIERAI/remedy-platform/internal/source/toolreplay"
)

// replayCase writes a synthetic recorded case (the replay's cache format) and loads it.
func replayCase(t *testing.T, cache map[string]any) *toolreplay.Source {
	t.Helper()
	dir := t.TempDir()
	b, _ := json.Marshal(cache)
	if err := os.WriteFile(filepath.Join(dir, "tool_cache.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := toolreplay.Load(dir, "ns")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const (
	kPods  = `GetResources:{"resource_type":"pods","name":"","namespace":"ns"}`
	kDeps  = `GetResources:{"resource_type":"deployments","name":"","namespace":"ns"}`
	kRS    = `GetResources:{"resource_type":"replicasets","name":"","namespace":"ns"}`
	kNodes = `GetResources:{"resource_type":"nodes","name":"","namespace":"ns"}`
)

func healthyBase() map[string]any {
	return map[string]any{
		kPods: "NAME          READY   STATUS    RESTARTS   AGE\napi-1-abc     1/1     Running   0          1m\nweb-2-def     1/1     Running   0          1m\n",
		kDeps: "NAME   READY   UP-TO-DATE   AVAILABLE   AGE\napi    1/1     1            1           1m\nweb    1/1     1            1           1m\n",
		kRS:   "NAME    DESIRED   CURRENT   READY   AGE\napi-1   1         1         1       1m\nweb-2   1         1         1       1m\n",
		// a FailedCreate that was followed by a successful create: history, not read (the replica set is complete)
		`DescribeResource:{"resource_type":"replicasets","name":"api-1","namespace":"ns"}`: "Name: api-1\nEvents:\n  Type     Reason            Age   From                   Message\n  ----     ------            ----  ----                   -------\n  Warning  FailedCreate      83s   replicaset-controller  Error creating: pods \"api-1-\" is forbidden: serviceaccount \"api\" not found\n",
		kNodes: "NAME     STATUS                     ROLES    AGE   VERSION\nmaster   Ready,SchedulingDisabled   master   1d    v1\nw1       Ready                      node     1d    v1\n",
		`CheckNodeServiceStatus:{"node_name":"w1","service_name":"kube-proxy"}`:         "● kube-proxy.service\n     Active: active (running) since x\n",
		`CheckNodeServiceStatus:{"node_name":"master","service_name":"kube-scheduler"}`: "● kube-scheduler.service\n     Active: active (running) since x\n",
		`GetAlerts:{}`: map[string]any{},
	}
}

func TestCobenchSignals(t *testing.T) {
	// healthy: no domain (the stale FailedCreate is not read)
	if r := domain.Triage(cobenchSignals(replayCase(t, healthyBase()), "ns")); !r.Unknown() {
		t.Fatalf("healthy case triaged as %v (%v)", r.Domains, r.Reasons)
	}
	// a stopped kube-proxy: node
	c := healthyBase()
	c[`CheckNodeServiceStatus:{"node_name":"w1","service_name":"kube-proxy"}`] = "● kube-proxy.service\n     Active: inactive (dead) since x\n"
	if r := domain.Triage(cobenchSignals(replayCase(t, c), "ns")); strings.Join(r.Domains, ",") != domain.Node {
		t.Fatalf("kube-proxy down: %v", r.Domains)
	}
	// an image pull failure, with its Service empty downstream: image only
	c = healthyBase()
	c[kPods] = "NAME          READY   STATUS             RESTARTS   AGE\napi-1-abc     1/1     Running            0          1m\nweb-3-xyz     0/1     ImagePullBackOff   0          1m\n"
	c[`GetResources:{"resource_type":"endpoints","name":"","namespace":"ns"}`] = "NAME   ENDPOINTS   AGE\nweb    <none>      1m\n"
	if r := domain.Triage(cobenchSignals(replayCase(t, c), "ns")); strings.Join(r.Domains, ",") != domain.Image {
		t.Fatalf("image pull: %v (%v)", r.Domains, r.Reasons)
	}
	// a replica set that cannot create its pods because of a quota: admission
	c = healthyBase()
	c[kDeps] = "NAME   READY   UP-TO-DATE   AVAILABLE   AGE\napi    1/1     1            1           1m\nweb    0/3     0            0           1m\n"
	c[kRS] = "NAME    DESIRED   CURRENT   READY   AGE\napi-1   1         1         1       1m\nweb-2   3         0         0       1m\n"
	c[`DescribeResource:{"resource_type":"replicasets","name":"web-2","namespace":"ns"}`] = "Name: web-2\nEvents:\n  Type     Reason        Age   From                   Message\n  ----     ------        ----  ----                   -------\n  Warning  FailedCreate  10s   replicaset-controller  Error creating: pods \"web-2-x\" is forbidden: exceeded quota: q, requested: pods=1, used: pods=10, limited: pods=10\n"
	if r := domain.Triage(cobenchSignals(replayCase(t, c), "ns")); strings.Join(r.Domains, ",") != domain.Admission {
		t.Fatalf("quota: %v (%v)", r.Domains, r.Reasons)
	}
}
