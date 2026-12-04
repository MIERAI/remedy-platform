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
	snap.Appliers = []string{"kubectl-client-side-apply"} // this environment deploys with kubectl apply
	got := map[string]DriftFinding{}
	for _, d := range snap.Drift(desired, since) {
		got[d.Kind+"/"+d.Name] = d
	}
	// added live: nodeSelector + tolerations (kubectl patch), an env var + a memory limit (kubectl set); NOT the env
	// var recorded under the applier (a webhook during its request), the restart annotation, defaults, status
	d := got["Deployment/pinned"]
	// (the scheduling fields are reported by the value comparison: not declared at all, whoever wrote them)
	want := []string{"nodeSelector {disk=ssd} (not in the repository)", "tolerations x: (not in the repository)",
		"container app env DEBUG set out of band by kubectl-set", "container app limits.memory set out of band by kubectl-set"}
	if !d.Recent || len(d.Diffs) != len(want) {
		t.Fatalf("pinned: %+v", d)
	}
	for i, w := range want {
		if !strings.HasPrefix(d.Diffs[i], w) {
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
	snap.Appliers = []string{"kubectl-client-side-apply", "kubectl-patch", "kubectl-set", "kubectl-edit", "kubectl"}
	if n := len(snap.Drift(desired, since)); n != 2 { // the declared replicas and the undeclared scheduling fields
		t.Errorf("with the managers as appliers: %d findings", n)
	}
}

// Scheduling fields live but not declared are drift whoever wrote them (here the applier's own name, as when an
// injector shares the deployer's field manager); the tolerations the cluster defaults are not.
func TestUndeclaredScheduling(t *testing.T) {
	live := podSpec{NodeSelector: map[string]string{"kubernetes.io/hostname": "nowhere"},
		Tolerations: []toleration{{Key: "node.kubernetes.io/not-ready", Operator: "Exists", Effect: "NoExecute"},
			{Key: "node.kubernetes.io/unreachable", Operator: "Exists", Effect: "NoExecute"}}}
	got, _ := undeclaredScheduling(live, map[string]any{})
	if len(got) != 1 || !strings.HasPrefix(got[0], "nodeSelector {kubernetes.io/hostname=nowhere}") {
		t.Fatalf("%v", got)
	}
	// declared in the repository: compared by value
	if got, _ := undeclaredScheduling(live, map[string]any{"nodeSelector": map[string]any{"kubernetes.io/hostname": "nowhere"}}); len(got) != 0 {
		t.Fatalf("%v", got)
	}
	if got, _ := undeclaredScheduling(live, map[string]any{"nodeSelector": map[string]any{"disk": "ssd"}}); len(got) != 1 || !strings.Contains(got[0], "(desired {disk=ssd})") {
		t.Fatalf("%v", got)
	}
	// only defaulted tolerations: nothing
	live.NodeSelector = nil
	if got, _ := undeclaredScheduling(live, map[string]any{}); len(got) != 0 {
		t.Fatalf("defaulted tolerations: %v", got)
	}
	live.Affinity = map[string]any{"nodeAffinity": map[string]any{}}
	if got, _ := undeclaredScheduling(live, map[string]any{}); len(got) != 1 || !strings.HasPrefix(got[0], "affinity nodeAffinity") {
		t.Fatalf("%v", got)
	}
}

// Value first: an ownership transfer (an applier switch, CSA → SSA) with identical values is no drift, whoever now
// owns the fields; only undeclared fields are attributed to managers.
func TestOwnershipTransferSameValues(t *testing.T) {
	live := `{"items":[{"kind":"Deployment","metadata":{"name":"api","managedFields":[
   {"manager":"new-applier","operation":"Apply","time":"2026-12-03T09:50:00Z","fieldsV1":
     {"f:spec":{"f:replicas":{},"f:template":{"f:spec":{"f:containers":{"k:{\"name\":\"api\"}":{"f:image":{},
       "f:env":{"k:{\"name\":\"MODE\"}":{}},"f:resources":{"f:limits":{"f:memory":{}}},"f:livenessProbe":{}}}}}}}}]},
  "spec":{"replicas":2,"template":{"spec":{"containers":[{"name":"api","image":"api:1","env":[{"name":"MODE","value":"x"}],
   "resources":{"limits":{"memory":"128Mi"}},"livenessProbe":{"httpGet":{"path":"/healthz","port":8080}}}]}}}},
 {"kind":"Service","metadata":{"name":"api","managedFields":[{"manager":"new-applier","operation":"Apply","time":"2026-12-03T09:50:00Z",
   "fieldsV1":{"f:spec":{"f:selector":{},"f:ports":{"k:{\"port\":80,\"protocol\":\"TCP\"}":{}}}}}]},
  "spec":{"selector":{"app":"api"},"ports":[{"port":80,"targetPort":8080}]}}]}`
	desiredYAML := `
- {kind: Deployment, metadata: {name: api}, spec: {replicas: 2, template: {spec: {containers: [{name: api, image: "api:1",
    env: [{name: MODE, value: x}], resources: {limits: {memory: 128Mi}}, livenessProbe: {httpGet: {path: /healthz, port: 8080}}}]}}}}
- {kind: Service, metadata: {name: api}, spec: {selector: {app: api}, ports: [{port: 80, targetPort: 8080}]}}
`
	snap, err := Parse([]byte(live), nil)
	if err != nil {
		t.Fatal(err)
	}
	var desired []map[string]any
	if err := yaml.Unmarshal([]byte(desiredYAML), &desired); err != nil {
		t.Fatal(err)
	}
	// new-applier is not a configured applier (the switch is not configured yet): still no drift
	if d := snap.Drift(desired, time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)); len(d) != 0 {
		t.Fatalf("%v", d)
	}
	if seen, any := snap.AppliersSeen(); seen || !any {
		t.Fatalf("appliers seen %v %v (the startup warning case)", seen, any)
	}
}
