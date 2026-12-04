package kubestate

import (
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// The applier owns what the repository declares; later writes by other managers (kubectl patch / set / edit) own
// what they touched. Defaulted fields have no manager; controllers write through subresources or are ignored.
const ownedLiveJSON = `{"items":[
 {"kind":"Deployment","metadata":{"name":"pinned","managedFields":[
   {"manager":"kubectl-client-side-apply","operation":"Update","time":"2026-12-01T00:00:00Z","fieldsV1":
     {"f:spec":{"f:replicas":{},"f:template":{"f:spec":{"f:containers":{"k:{\"name\":\"app\"}":{".":{},"f:image":{},"f:name":{},
       "f:env":{"k:{\"name\":\"INJECTED\"}":{}}}}}}}}},
   {"manager":"kubectl-patch","operation":"Update","time":"2026-12-03T09:50:00Z","fieldsV1":
     {"f:spec":{"f:template":{"f:spec":{"f:nodeSelector":{"f:disk":{}},"f:tolerations":{}}}}}},
   {"manager":"kubectl-set","operation":"Update","time":"2026-12-03T09:51:00Z","fieldsV1":
     {"f:spec":{"f:template":{"f:spec":{"f:containers":{"k:{\"name\":\"app\"}":{"f:env":{"k:{\"name\":\"DEBUG\"}":{".":{},"f:name":{},"f:value":{}}},
       "f:resources":{"f:limits":{"f:memory":{}}}}}}}}}},
   {"manager":"kubectl-rollout","operation":"Update","time":"2026-12-03T09:52:00Z","fieldsV1":
     {"f:spec":{"f:template":{"f:metadata":{"f:annotations":{"f:kubectl.kubernetes.io/restartedAt":{}}}}}}},
   {"manager":"kube-controller-manager","operation":"Update","subresource":"status","time":"2026-12-03T09:53:00Z","fieldsV1":{"f:status":{}}}]},
  "spec":{"replicas":2,"template":{"spec":{"dnsPolicy":"ClusterFirst","nodeSelector":{"disk":"ssd"},"tolerations":[{"key":"x","operator":"Exists"}],
   "containers":[{"name":"app","image":"app:1","imagePullPolicy":"IfNotPresent","terminationMessagePath":"/dev/termination-log",
    "env":[{"name":"INJECTED","value":"1"},{"name":"DEBUG","value":"1"}],"resources":{"limits":{"memory":"64Mi"}}}]}}}},
 {"kind":"Deployment","metadata":{"name":"hpa","managedFields":[
   {"manager":"kubectl-client-side-apply","operation":"Update","time":"2026-12-01T00:00:00Z","fieldsV1":{"f:spec":{"f:replicas":{}}}},
   {"manager":"kube-controller-manager","operation":"Update","subresource":"scale","time":"2026-12-03T09:55:00Z","fieldsV1":{"f:spec":{"f:replicas":{}}}}]},
  "spec":{"replicas":6,"template":{"spec":{"terminationGracePeriodSeconds":30,"containers":[{"name":"h","image":"h:1","imagePullPolicy":"Always"}]}}}},
 {"kind":"HorizontalPodAutoscaler","metadata":{"name":"hpa"},"spec":{"scaleTargetRef":{"kind":"Deployment","name":"hpa"},"maxReplicas":10}},
 {"kind":"Deployment","metadata":{"name":"zeroed","managedFields":[
   {"manager":"kubectl-client-side-apply","operation":"Update","time":"2026-12-01T00:00:00Z","fieldsV1":{"f:spec":{"f:template":{}}}},
   {"manager":"kubectl","operation":"Update","subresource":"scale","time":"2026-12-03T09:57:00Z","fieldsV1":{"f:spec":{"f:replicas":{}}}}]},
  "spec":{"replicas":0,"template":{"spec":{"containers":[{"name":"z","image":"z:1"}]}}}},
 {"kind":"Deployment","metadata":{"name":"declared","managedFields":[
   {"manager":"kubectl","operation":"Update","subresource":"scale","time":"2026-12-03T09:57:00Z","fieldsV1":{"f:spec":{"f:replicas":{}}}}]},
  "spec":{"replicas":0,"template":{"spec":{"containers":[{"name":"d","image":"d:1"}]}}}},
 {"kind":"Service","metadata":{"name":"svc","managedFields":[
   {"manager":"kubectl-edit","operation":"Update","time":"2026-12-03T09:56:00Z","fieldsV1":{"f:spec":{"f:ports":{"k:{\"port\":9000,\"protocol\":\"TCP\"}":{}}}}}]},
  "spec":{"selector":{"app":"svc"},"ports":[{"port":80,"targetPort":80},{"port":9000,"targetPort":9000}]}}
]}`

const ownedDesiredYAML = `
- {kind: Deployment, metadata: {name: pinned}, spec: {replicas: 2, template: {spec: {containers: [{name: app, image: "app:1"}]}}}}
- {kind: Deployment, metadata: {name: hpa}, spec: {replicas: 2, template: {spec: {containers: [{name: h, image: "h:1"}]}}}}
- {kind: Deployment, metadata: {name: zeroed}, spec: {template: {spec: {containers: [{name: z, image: "z:1"}]}}}}
- {kind: Deployment, metadata: {name: declared}, spec: {replicas: 3, template: {spec: {containers: [{name: d, image: "d:1"}]}}}}
- {kind: Service, metadata: {name: svc}, spec: {selector: {app: svc}, ports: [{port: 80, targetPort: 80}]}}
`

func TestOwnedDrift(t *testing.T) {
	snap, err := Parse([]byte(ownedLiveJSON), nil)
	if err != nil {
		t.Fatal(err)
	}
	var desired []map[string]any
	if err := yaml.Unmarshal([]byte(ownedDesiredYAML), &desired); err != nil {
		t.Fatal(err)
	}
	since := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	got := map[string]DriftFinding{}
	for _, d := range snap.Drift(desired, since) {
		got[d.Kind+"/"+d.Name] = d
	}
	// added live: nodeSelector + tolerations (kubectl patch), an env var + a memory limit (kubectl set); NOT the env
	// var recorded under the applier (a webhook during its request), the restart annotation, defaults, status
	d := got["Deployment/pinned"]
	want := []string{"nodeSelector", "tolerations", "container app env DEBUG", "container app limits.memory"}
	if !d.Recent || len(d.Diffs) != len(want) {
		t.Fatalf("pinned: %+v", d)
	}
	for i, w := range want {
		if !strings.HasPrefix(d.Diffs[i], w+" set out of band") || !strings.Contains(d.Diffs[i], "by kubectl-") {
			t.Errorf("pinned diff %d: %q, want %s", i, d.Diffs[i], w)
		}
	}
	// negative: HPA-owned replicas (scale subresource) and defaulted fields are no drift
	if f, ok := got["Deployment/hpa"]; ok {
		t.Errorf("hpa: %+v", f)
	}
	if d := got["Service/svc"]; len(d.Diffs) != 1 || !strings.HasPrefix(d.Diffs[0], "port 9000 set out of band by kubectl-edit") {
		t.Errorf("svc: %+v", d)
	}
	// replicas scaled to 0 by hand (kubectl scale, the scale subresource) where the repository does not declare
	// replicas: drift (eligible for resync); declared replicas: reported once, by the value comparison
	if d := got["Deployment/zeroed"]; !d.Recent || len(d.Diffs) != 1 || !strings.HasPrefix(d.Diffs[0], "replicas 0 (repository default 1) set out of band by kubectl") {
		t.Errorf("zeroed: %+v", d)
	}
	if d := got["Deployment/declared"]; len(d.Diffs) != 1 || d.Diffs[0] != "replicas 0 (desired 3)" {
		t.Errorf("declared: %+v", d)
	}
	// an operator's own applier name: its writes are not out of band
	snap.Appliers = append(DefaultAppliers, "kubectl-patch", "kubectl-set", "kubectl-edit", "kubectl")
	if n := len(snap.Drift(desired, since)); n != 1 { // only the declared replicas (value comparison)
		t.Errorf("with the managers as appliers: %d findings", n)
	}
}
