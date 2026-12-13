package main

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

func obj(t *testing.T, s string) map[string]any {
	t.Helper()
	var o map[string]any
	if err := json.Unmarshal([]byte(s), &o); err != nil {
		t.Fatal(err)
	}
	return o
}

func fp(t *testing.T, kind, s string) (string, string, bool) {
	t.Helper()
	return fingerprint(kind, obj(t, s))
}

func TestFingerprintIgnoresServerFieldsAndStatus(t *testing.T) {
	a := `{"metadata":{"name":"d","namespace":"monitoring","resourceVersion":"1","uid":"u1","generation":3,"creationTimestamp":"2026-12-12T00:00:00Z",
	  "annotations":{"deployment.kubernetes.io/revision":"4"}},"spec":{"replicas":1},"status":{"readyReplicas":1}}`
	b := `{"metadata":{"name":"d","namespace":"monitoring","resourceVersion":"99","uid":"u2","generation":9,"creationTimestamp":"2026-12-13T00:00:00Z",
	  "annotations":{"deployment.kubernetes.io/revision":"7"}},"spec":{"replicas":1},"status":{"readyReplicas":0}}`
	ida, fa, ok := fp(t, "deployments", a)
	_, fb, _ := fp(t, "deployments", b)
	if !ok || ida != "deployments/monitoring/d" || fa != fb {
		t.Fatalf("volatile fields changed the fingerprint: %s %s %s", ida, fa, fb)
	}
	_, fc, _ := fp(t, "deployments", strings.Replace(a, `"replicas":1`, `"replicas":0`, 1))
	if fc == fa {
		t.Fatal("a changed spec did not change the fingerprint")
	}
}

func TestFingerprintLaneNamespacesAndNeverSecrets(t *testing.T) {
	if _, _, ok := fp(t, "deployments", `{"metadata":{"name":"web","namespace":"storefront-zoob"},"spec":{}}`); ok {
		t.Fatal("an object inside a lane namespace belongs to the lane's own gate")
	}
	id, f, ok := fp(t, "namespaces", `{"metadata":{"name":"storefront-zoob","labels":{"x":"1"}}}`)
	if !ok || id != "namespaces//storefront-zoob" || f != "exists" {
		t.Fatalf("a lane namespace is only checked for existing: %s %s %v", id, f, ok)
	}
	if _, _, ok := fp(t, "secrets", `{"metadata":{"name":"s","namespace":"monitoring"},"data":{"k":"v"}}`); ok {
		t.Fatal("secrets are never part of the inventory")
	}
	if _, _, ok := fp(t, "configmaps", `{"metadata":{"name":"leader","namespace":"kube-system","annotations":{"control-plane.alpha.kubernetes.io/leader":"{}"}}}`); ok {
		t.Fatal("leader election records change all the time")
	}
}

func TestFingerprintNodesTaintsAndLabelsOnly(t *testing.T) {
	base := `{"metadata":{"name":"n","labels":{"a":"b"},"annotations":{"k3s.io/x":"1"}},"spec":{"taints":[]},"status":{"x":1}}`
	_, f0, _ := fp(t, "nodes", base)
	_, f1, _ := fp(t, "nodes", strings.Replace(base, `"k3s.io/x":"1"`, `"k3s.io/x":"2"`, 1))
	if f0 != f1 {
		t.Fatal("node annotations change constantly and must not count")
	}
	_, f2, _ := fp(t, "nodes", strings.Replace(base, `"taints":[]`, `"taints":[{"key":"k","effect":"NoSchedule"}]`, 1))
	if f2 == f0 {
		t.Fatal("a node taint must count")
	}
	_, f3, _ := fp(t, "nodes", strings.Replace(base, `"a":"b"`, `"a":"c"`, 1))
	if f3 == f0 {
		t.Fatal("a node label must count")
	}
}

func TestFingerprintContentKinds(t *testing.T) {
	cm := `{"metadata":{"name":"c","namespace":"kube-system"},"data":{"k":"v"}}`
	_, a, _ := fp(t, "configmaps", cm)
	_, b, _ := fp(t, "configmaps", strings.Replace(cm, `"v"`, `"w"`, 1))
	if a == b {
		t.Fatal("a changed ConfigMap value must count")
	}
	_, c, _ := fp(t, "prometheusrules.monitoring.coreos.com", `{"metadata":{"name":"r","namespace":"monitoring"},"spec":{"groups":[1]}}`)
	_, d, _ := fp(t, "prometheusrules.monitoring.coreos.com", `{"metadata":{"name":"r","namespace":"monitoring"},"spec":{"groups":[2]}}`)
	if c == d {
		t.Fatal("a changed alert rule must count")
	}
}

func TestDiffInventory(t *testing.T) {
	base := clusterInventory{"a": "1", "b": "1", "c": "1"}
	now := clusterInventory{"a": "1", "b": "2", "d": "1"}
	got := strings.Join(diffInventory(base, now, 10), ";")
	if got != "removed c;changed b;added d" {
		t.Fatalf("diff: %q", got)
	}
	if d := diffInventory(base, base, 10); len(d) != 0 {
		t.Fatalf("no difference expected: %v", d)
	}
	many := clusterInventory{}
	for _, k := range []string{"1", "2", "3", "4", "5"} {
		many["x"+k] = "1"
	}
	d := diffInventory(clusterInventory{}, many, 2)
	if len(d) != 3 || !strings.Contains(d[2], "3 more") {
		t.Fatalf("cap: %v", d)
	}
}

func TestParseInventory(t *testing.T) {
	inv := clusterInventory{}
	out := `{"items":[{"metadata":{"name":"a","namespace":"monitoring"},"spec":{}},{"metadata":{"name":"b","namespace":"storefront-zoo"},"spec":{}}]}`
	if err := parseInventory("deployments", out, inv); err != nil {
		t.Fatal(err)
	}
	if len(inv) != 1 || inv["deployments/monitoring/a"] == "" {
		t.Fatalf("inventory: %v", inv)
	}
	if err := parseInventory("deployments", "not json", inv); err == nil {
		t.Fatal("a broken answer must be an error, never an empty inventory")
	}
}

func TestIntegrityDefaultOnAndStaleBaseline(t *testing.T) {
	t.Setenv("ZOO_INTEGRITY", "")
	if !integrityOn() {
		t.Fatal("integrity is on by default")
	}
	for _, off := range []string{"off", "0", "false", "no", "OFF"} {
		t.Setenv("ZOO_INTEGRITY", off)
		if integrityOn() {
			t.Fatalf("ZOO_INTEGRITY=%s must switch it off", off)
		}
	}
	for _, c := range []struct {
		was, now string
		want     bool
	}{{"a", "b", true}, {"a", "a", false}, {"", "b", false}, {"a", "", false}} {
		if got := baselineStale(c.was, c.now); got != c.want {
			t.Errorf("baselineStale(%q,%q)=%v", c.was, c.now, got)
		}
	}
}

func alertSeries(name, svc string) series {
	return series{Metric: map[string]string{"alertname": name, "service": svc, "alertstate": "firing", "namespace": "storefront-zoob"}}
}

func stateSeries(name, svc string, at int64) series {
	return series{Metric: map[string]string{"alertname": name, "service": svc, "namespace": "storefront-zoob"}, Value: []any{1.0, strconv.FormatInt(at, 10)}}
}

// 2026-12-12: a traffic-drop alert that compares with the hour before and became active before the reset is the
// removed load talking, not a fault; one that became active after the reset is real.
func TestDropStaleHistory(t *testing.T) {
	since := time.Unix(1_000_000, 0)
	alerts := []series{alertSeries("RemedyServiceTrafficDrop", "web"), alertSeries("RemedyServiceTrafficDrop", "api"),
		alertSeries("ErrorBudgetBurn", "web"), alertSeries("RemedyServiceTrafficDrop", "worker")}
	state := []series{stateSeries("RemedyServiceTrafficDrop", "web", 999_000), // before the reset: stale
		stateSeries("RemedyServiceTrafficDrop", "api", 1_000_100), // after: real
		stateSeries("ErrorBudgetBurn", "web", 999_000)}            // not a history alert: always counts; worker: no activation time: counts
	kept, dropped := dropStaleHistory(alerts, state, since)
	var names []string
	for _, k := range kept {
		names = append(names, k.Metric["alertname"]+"/"+k.Metric["service"])
	}
	sort.Strings(names)
	if got := strings.Join(names, " "); got != "ErrorBudgetBurn/web RemedyServiceTrafficDrop/api RemedyServiceTrafficDrop/worker" {
		t.Fatalf("kept: %s", got)
	}
	if len(dropped) != 1 || dropped[0] != "RemedyServiceTrafficDrop" {
		t.Fatalf("dropped: %v", dropped)
	}
	if k, d := dropStaleHistory(alerts, nil, since); len(k) != 4 || len(d) != 0 {
		t.Fatal("without activation times nothing may be dropped")
	}
}

func TestFingerprintSkipsLaneBoundVolumes(t *testing.T) {
	pv := func(ns string) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": "pvc-1"},
			"spec": map[string]any{"claimRef": map[string]any{"namespace": ns}}}
	}
	if _, _, ok := fingerprint("persistentvolumes", pv("storefront-zoo")); ok {
		t.Fatal("a volume claimed from a lane namespace must be left out")
	}
	if _, _, ok := fingerprint("persistentvolumes", pv("monitoring")); !ok {
		t.Fatal("a volume claimed outside the lanes must be kept")
	}
}

func TestFingerprintCoreDNSIgnoresNodeHosts(t *testing.T) {
	cm := func(hosts, corefile, applied string) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": "coredns", "namespace": "kube-system",
			"annotations": map[string]any{"objectset.rio.cattle.io/applied": applied}},
			"data": map[string]any{"Corefile": corefile, "NodeHosts": hosts}}
	}
	_, a, _ := fingerprint("configmaps", cm("10.0.0.1 n1\n", ".:53 {}", "x"))
	_, b, _ := fingerprint("configmaps", cm("10.0.0.9 n1\n10.0.0.2 n2\n", ".:53 {}", "y"))
	if a != b {
		t.Fatal("a rewritten node list must not change the CoreDNS fingerprint")
	}
	_, c, _ := fingerprint("configmaps", cm("10.0.0.1 n1\n", ".:53 { forward . 1.1.1.1 }", "x"))
	if a == c {
		t.Fatal("a changed Corefile must change the CoreDNS fingerprint")
	}
	other := cm("a", "b", "x")
	other["metadata"].(map[string]any)["name"] = "other"
	_, d, _ := fingerprint("configmaps", other)
	other["data"].(map[string]any)["NodeHosts"] = "z"
	_, e, _ := fingerprint("configmaps", other)
	if d == e {
		t.Fatal("only CoreDNS is exempt: another ConfigMap's NodeHosts key still counts")
	}
}
