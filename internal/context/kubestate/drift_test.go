package kubestate

import (
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const liveJSON = `{"items":[
 {"kind":"Deployment","metadata":{"name":"api","managedFields":[{"time":"2026-12-03T09:58:00Z"}]},
  "spec":{"replicas":0,"selector":{"matchLabels":{"app":"api"}},"template":{"metadata":{"labels":{"app":"api"}},"spec":{"containers":[
   {"name":"api","image":"docker.io/shop/api:1","resources":{"limits":{"cpu":"500m","memory":"128Mi"}},
    "livenessProbe":{"httpGet":{"path":"/healthz","port":8080}}}]}}}},
 {"kind":"Deployment","metadata":{"name":"web","managedFields":[{"time":"2026-12-01T00:00:00Z"}]},
  "spec":{"replicas":1,"selector":{"matchLabels":{"app":"web"}},"template":{"metadata":{"labels":{"app":"web"}},"spec":{"containers":[
   {"name":"web","image":"shop/web:2"}]}}}},
 {"kind":"Deployment","metadata":{"name":"scaled","managedFields":[{"time":"2026-12-03T09:59:00Z"}]},
  "spec":{"replicas":7,"selector":{"matchLabels":{"app":"s"}},"template":{"metadata":{"labels":{"app":"s"}},"spec":{"containers":[{"name":"s","image":"s:1"}]}}}},
 {"kind":"HorizontalPodAutoscaler","metadata":{"name":"scaled"},"spec":{"scaleTargetRef":{"kind":"Deployment","name":"scaled"},"maxReplicas":10}},
 {"kind":"Service","metadata":{"name":"api","managedFields":[{"time":"2026-12-03T09:59:30Z"}]},
  "spec":{"selector":{"app":"api"},"ports":[{"port":80,"targetPort":"metrics"}]}}
]}`

const desiredYAML = `
- {apiVersion: apps/v1, kind: Deployment, metadata: {name: api}, spec: {replicas: 2, template: {spec: {containers: [
    {name: api, image: "shop/api:1", resources: {limits: {cpu: "0.5", memory: 128Mi}}, livenessProbe: {httpGet: {path: /healthz, port: 8080}}}]}}}}
- {apiVersion: apps/v1, kind: Deployment, metadata: {name: web}, spec: {replicas: 2, template: {spec: {containers: [{name: web, image: "shop/web:2"}]}}}}
- {apiVersion: apps/v1, kind: Deployment, metadata: {name: scaled}, spec: {replicas: 2, template: {spec: {containers: [{name: s, image: "s:1"}]}}}}
- {apiVersion: apps/v1, kind: Deployment, metadata: {name: gone}, spec: {replicas: 1}}
- {apiVersion: v1, kind: Service, metadata: {name: api}, spec: {selector: {app: api}, ports: [{port: 80, targetPort: http}]}}
- {apiVersion: v1, kind: ConfigMap, metadata: {name: c}, data: {a: b}}
`

func TestDrift(t *testing.T) {
	snap, err := Parse([]byte(liveJSON), nil)
	if err != nil {
		t.Fatal(err)
	}
	var desired []map[string]any
	if err := yaml.Unmarshal([]byte(desiredYAML), &desired); err != nil {
		t.Fatal(err)
	}
	since := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	got := map[string]DriftFinding{}
	for _, d := range snap.Drift(desired, since) {
		got[d.Kind+"/"+d.Name] = d
	}
	// replicas scaled to 0 by hand: drift, recent; image docker.io/ normalized and 0.5 = 500m: no diff
	if d := got["Deployment/api"]; !d.Recent || strings.Join(d.Diffs, ";") != "replicas 0 (desired 2)" {
		t.Errorf("api: %+v", d)
	}
	// an old drift is reported but not recent
	if d := got["Deployment/web"]; d.Recent || len(d.Diffs) != 1 {
		t.Errorf("web: %+v", d)
	}
	// replicas of an HPA-scaled workload are the HPA's
	if _, ok := got["Deployment/scaled"]; ok {
		t.Errorf("HPA-scaled replicas counted: %+v", got["Deployment/scaled"])
	}
	if d := got["Deployment/gone"]; !d.Missing || !d.Recent {
		t.Errorf("gone: %+v", d)
	}
	if d := got["Service/api"]; !d.Recent || !strings.Contains(strings.Join(d.Diffs, ";"), "targetPort metrics (desired http)") {
		t.Errorf("service: %+v", d)
	}
	if len(got) != 4 {
		t.Errorf("findings %v", got)
	}
	f := Facts{Drift: snap.Drift(desired, since), DriftChecked: true}
	l := f.Labels()
	if l[LabelDrift] != "3" || l[LabelDriftKind] != "" || !f.Notable() || !strings.Contains(f.Text(), "Drift: Deployment api") {
		t.Errorf("labels %v", l)
	}
	f.Drift = f.Drift[:1] // only api
	if l = f.Labels(); l[LabelDrift] != "1" || l[LabelDriftKind] != "Deployment" || l[LabelDriftName] != "api" || l[LabelDriftDiffs] != "replicas 0 (desired 2)" {
		t.Errorf("one: %v", l)
	}
	if l = (Facts{}).Labels(); l[LabelDrift] != "" {
		t.Error("drift label without a comparison")
	}
}
