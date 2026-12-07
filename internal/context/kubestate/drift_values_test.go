package kubestate

import (
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// Values the value comparison used to skip: a declared env var's value (WORK_TIME live-edited), a reference's target,
// args / command, volumes by name and source. Names only in the text.
const valuesLive = `{"items":[
 {"kind":"Deployment","metadata":{"name":"worker","managedFields":[{"time":"2026-12-03T09:58:00Z"}]},
  "spec":{"replicas":1,"selector":{"matchLabels":{"app":"w"}},"template":{"metadata":{"labels":{"app":"w"}},"spec":{
   "volumes":[{"name":"tls","secret":{"secretName":"worker-tls","defaultMode":420}},{"name":"cfg","configMap":{"name":"c"}}],
   "containers":[{"name":"worker","image":"w:1","args":["--fast"],
    "env":[{"name":"WORK_TIME","value":"45s"},{"name":"TX","value":"1s"},{"name":"DB","valueFrom":{"secretKeyRef":{"name":"pg","key":"uri"}}},
           {"name":"NS","valueFrom":{"fieldRef":{"apiVersion":"v1","fieldPath":"metadata.namespace"}}}]}]}}}},
 {"kind":"Deployment","metadata":{"name":"clean","managedFields":[{"time":"2026-12-03T09:58:00Z"}]},
  "spec":{"replicas":1,"selector":{"matchLabels":{"app":"c"}},"template":{"metadata":{"labels":{"app":"c"}},"spec":{
   "volumes":[{"name":"cfg","configMap":{"name":"c","defaultMode":420}}],
   "containers":[{"name":"c","image":"c:1","env":[{"name":"A","value":"1"},{"name":"NS","valueFrom":{"fieldRef":{"apiVersion":"v1","fieldPath":"metadata.namespace"}}}]}]}}}}
]}`

const valuesDesired = `
- kind: Deployment
  metadata: {name: worker}
  spec: {replicas: 1, template: {spec: {
    volumes: [{name: cfg, configMap: {name: c}}],
    containers: [{name: worker, image: "w:1", args: ["--slow"], env: [
      {name: WORK_TIME, value: "100ms"}, {name: TX, value: "1s"},
      {name: DB, valueFrom: {secretKeyRef: {name: pg, key: url}}},
      {name: NS, valueFrom: {fieldRef: {fieldPath: metadata.namespace}}}]}]}}}
- kind: Deployment
  metadata: {name: clean}
  spec: {replicas: 1, template: {spec: {
    volumes: [{name: cfg, configMap: {name: c}}],
    containers: [{name: c, image: "c:1", env: [{name: A, value: "1"}, {name: NS, valueFrom: {fieldRef: {fieldPath: metadata.namespace}}}]}]}}}
`

func TestDriftValues(t *testing.T) {
	snap, err := Parse([]byte(valuesLive), nil)
	if err != nil {
		t.Fatal(err)
	}
	var desired []map[string]any
	if err := yaml.Unmarshal([]byte(valuesDesired), &desired); err != nil {
		t.Fatal(err)
	}
	got := map[string]DriftFinding{}
	for _, d := range snap.Drift(desired, time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)) {
		got[d.Name] = d
	}
	w := strings.Join(got["worker"].Diffs, ";")
	for _, want := range []string{"container worker env WORK_TIME differs from the repository", "container worker env DB differs from the repository",
		"container worker args differ from the repository", "volume tls not in the repository"} {
		if !strings.Contains(w, want) {
			t.Errorf("missing %q in %s", want, w)
		}
	}
	for _, not := range []string{"env TX", "env NS", "volume cfg", "45s", "100ms"} { // equal values, API defaults, and never a value
		if strings.Contains(w, not) {
			t.Errorf("unexpected %q in %s", not, w)
		}
	}
	if !got["worker"].Recent || strings.Join(got["worker"].Undeclared, ",") != "volume tls" {
		t.Errorf("%+v", got["worker"])
	}
	if _, ok := got["clean"]; ok {
		t.Errorf("a workload that matches the repository: %+v", got["clean"])
	}
}

func TestNodeTaints(t *testing.T) {
	raw := `{"items":[
 {"kind":"Node","metadata":{"name":"n1","managedFields":[
   {"manager":"kubectl-taint","operation":"Update","time":"2026-12-03T09:50:00Z","fieldsV1":{"f:spec":{"f:taints":{}}}}]},
  "spec":{"taints":[{"key":"maintenance","value":"true","effect":"NoSchedule"},{"key":"node.kubernetes.io/not-ready","effect":"NoExecute"},{"key":"soft","effect":"PreferNoSchedule"}]}},
 {"kind":"Node","metadata":{"name":"n2","managedFields":[
   {"manager":"kubectl-taint","operation":"Update","time":"2026-11-01T00:00:00Z","fieldsV1":{"f:spec":{"f:taints":{}}}}]},
  "spec":{"taints":[{"key":"old","effect":"NoSchedule"}]}},
 {"kind":"Node","metadata":{"name":"n3","managedFields":[
   {"manager":"kubelet","operation":"Update","time":"2026-12-03T09:50:00Z","fieldsV1":{"f:spec":{"f:taints":{}}}}]},
  "spec":{"taints":[{"key":"x","effect":"NoSchedule"}]}},
 {"kind":"Pod","metadata":{"name":"ignored"}}]}`
	nodes, err := ParseNodes([]byte(raw))
	if err != nil || len(nodes) != 3 {
		t.Fatalf("%v %v", nodes, err)
	}
	got := NodeTaints(nodes, &Snapshot{}, time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC))
	if strings.Join(got, ";") != "n1 maintenance=true:NoSchedule" {
		t.Fatalf("%v", got)
	}
	f := Facts{NodeTaints: got, NodesChecked: true}
	if l := f.Labels(); l[LabelNodeTaint] != "1" || !f.Notable() || !strings.Contains(f.Text(), "n1 maintenance=true:NoSchedule") {
		t.Errorf("%v", f.Labels())
	}
	if l := (Facts{}).Labels(); l[LabelNodeTaint] != "" {
		t.Error("label without reading the nodes")
	}
}
