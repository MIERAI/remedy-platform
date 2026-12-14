package kubestate

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// clusterFake: a fake Getter that is also a ClusterGetter; cluster answers per first kind, failing kinds error.
type clusterFake struct {
	fake
	cluster map[string][]map[string]any // first kind of the call → items
	fail    map[string]bool
	ccalls  []string
}

func (c *clusterFake) GetCluster(_ context.Context, kinds ...string) ([]byte, error) {
	c.ccalls = append(c.ccalls, kinds[0])
	if c.fail[kinds[0]] {
		return nil, errors.New("forbidden")
	}
	return json.Marshal(map[string]any{"items": c.cluster[kinds[0]]})
}

func obj(kind, ns, name string, created time.Duration, manager string, extra map[string]any) map[string]any {
	md := map[string]any{"name": name, "creationTimestamp": ts(created)}
	if ns != "" {
		md["namespace"] = ns
	}
	if manager != "" {
		md["managedFields"] = managed(manager, created)
	}
	o := map[string]any{"kind": kind, "metadata": md}
	for k, v := range extra {
		if k == "ownerReferences" {
			md[k] = v
			continue
		}
		o[k] = v
	}
	return o
}

func jobSpec(par int) map[string]any {
	return map[string]any{"parallelism": par, "template": map[string]any{"spec": map[string]any{"containers": []any{
		map[string]any{"name": "shard", "image": "alpine:3", "command": []any{"sh", "-c", "sleep 3600 token=abc"}}}}}}
}

func clusterWorld() *clusterFake {
	objs := healthy()
	unschedulable(objs, "postgres-5d8f9c7b4-eeeee", "0/1 nodes are available: 1 Too many pods.")
	return &clusterFake{fake: fake{objs: objs}, cluster: map[string][]map[string]any{
		ClusterWorkloadKinds[0]: {
			obj("Job", "adhoc", "backfill", -10*time.Minute, "kubectl-create",
				map[string]any{"spec": jobSpec(600), "status": map[string]any{"active": 110}}),
			// negatives: owned by a CronJob, a system namespace, written by the applier, old, the target's namespace
			obj("Job", "batch", "nightly-123", -5*time.Minute, "kube-controller-manager",
				map[string]any{"spec": jobSpec(1), "status": map[string]any{"active": 1}, "ownerReferences": []any{map[string]any{"kind": "CronJob", "name": "nightly"}}}),
			obj("DaemonSet", "kube-system", "kube-proxy", -10*time.Minute, "kubectl-create", map[string]any{"spec": map[string]any{}}),
			obj("Deployment", "other-team", "app", -10*time.Minute, "argocd-controller", map[string]any{"spec": map[string]any{"replicas": 3}}),
			obj("Deployment", "old", "legacy", -72*time.Hour, "kubectl-create", map[string]any{"spec": map[string]any{"replicas": 3}}),
			obj("Job", "shop", "local", -10*time.Minute, "kubectl-create", map[string]any{"spec": jobSpec(1)}),
		},
		ClusterHookKinds[0]: {
			obj("Namespace", "", "shop", -999*time.Hour, "", map[string]any{}),
			obj("ValidatingWebhookConfiguration", "", "old-hook", -72*time.Hour, "helm", map[string]any{"webhooks": []any{
				map[string]any{"name": "old.example", "rules": []any{map[string]any{"operations": []any{"CREATE"}, "resources": []any{"pods"}}}}}}),
			obj("MutatingWebhookConfiguration", "", "inject", -20*time.Minute, "kubectl-client-side-apply", map[string]any{"webhooks": []any{
				map[string]any{"name": "inject.example", "failurePolicy": "Ignore",
					"rules": []any{map[string]any{"operations": []any{"CREATE"}, "resources": []any{"pods"}}}}}}),
		},
		ClusterPolicyKinds[0]: {
			obj("ValidatingAdmissionPolicy", "", "freeze", -15*time.Minute, "kubectl-client-side-apply", map[string]any{"spec": map[string]any{
				"matchConstraints": map[string]any{"resourceRules": []any{map[string]any{"operations": []any{"CREATE", "UPDATE"}, "resources": []any{"endpointslices"}}}},
				"validations":      []any{map[string]any{"expression": "false", "message": "change freeze"}}}}),
			obj("ValidatingAdmissionPolicyBinding", "", "freeze-shop", -15*time.Minute, "kubectl-client-side-apply", map[string]any{"spec": map[string]any{
				"policyName": "freeze", "validationActions": []any{"Deny"},
				"matchResources": map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": "shop"}}}}}),
			// negative: selects another namespace
			obj("ValidatingAdmissionPolicyBinding", "", "freeze-other", -15*time.Minute, "kubectl-client-side-apply", map[string]any{"spec": map[string]any{
				"policyName": "freeze", "validationActions": []any{"Deny"},
				"matchResources": map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": "elsewhere"}}}}}),
		},
	}}
}

func clusterEnrich(t *testing.T, g Getter, on bool) contract.Symptom {
	t.Helper()
	p := &Provider{Get: g, Now: func() time.Time { return t0 }, ClusterWide: on}
	s := contract.Symptom{Kind: "availability-burn", StartsAt: t0.Add(-5 * time.Minute),
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web"}}
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestClusterWideOffUnchanged(t *testing.T) {
	c := clusterWorld()
	off := clusterEnrich(t, c, false)
	if len(c.ccalls) != 0 {
		t.Fatalf("cluster calls with the switch off: %v", c.ccalls)
	}
	// byte for byte what a plain Getter gives
	plain := clusterEnrich(t, &fake{objs: c.objs}, false)
	if !reflect.DeepEqual(off, plain) {
		t.Fatalf("off differs from a plain getter:\n%v\n%v", off, plain)
	}
	if _, ok := off.Target.Labels[LabelForeign]; ok {
		t.Fatal("foreign label with the switch off")
	}
	// on, but the getter cannot read the cluster: as off
	if on := clusterEnrich(t, &fake{objs: c.objs}, true); !reflect.DeepEqual(on, plain) {
		t.Fatal("a getter without cluster access changed the result")
	}
}

func TestClusterWideForeignAndAdmission(t *testing.T) {
	c := clusterWorld()
	s := clusterEnrich(t, c, true)
	l, txt := s.Target.Labels, s.Annotations[AnnotationState]
	if l[LabelForeign] != "1" || l[LabelForeignObjects] != "Job/adhoc/backfill" {
		t.Fatalf("foreign labels %v", l)
	}
	if l[LabelAdmission] != "2" || l[LabelAdmissionObjs] != "ValidatingAdmissionPolicyBinding/freeze-shop+MutatingWebhookConfiguration/inject" {
		t.Fatalf("admission labels %v", l)
	}
	for _, want := range []string{
		"Foreign: Job backfill in namespace adhoc", "parallelism 600, 110 active pods", "created by kubectl-create", "token=***",
		"Admission: cluster-level ValidatingAdmissionPolicyBinding freeze-shop applies to namespace shop (namespace selector kubernetes.io/metadata.name=shop)",
		`binds policy freeze (actions Deny); matches CREATE/UPDATE endpointslices`, `message "change freeze"`,
		"MutatingWebhookConfiguration inject applies to namespace shop (every namespace)", "How to read the Foreign / Admission lines"} {
		if !strings.Contains(txt, want) {
			t.Errorf("text lacks %q:\n%s", want, txt)
		}
	}
	for _, not := range []string{"nightly", "kube-proxy", "other-team", "legacy", "Job local", "old-hook", "freeze-other"} {
		if strings.Contains(txt, not) {
			t.Errorf("text has %q:\n%s", not, txt)
		}
	}
	if len(c.ccalls) != 3 {
		t.Errorf("cluster calls %v", c.ccalls)
	}
}

// no pod of the namespace is blocked for capacity: foreign workloads are not even read
func TestClusterWideForeignNeedsCapacityBlock(t *testing.T) {
	c := clusterWorld()
	c.objs = healthy()
	s := clusterEnrich(t, c, true)
	if s.Target.Labels[LabelForeign] != "0" || strings.Contains(s.Annotations[AnnotationState], "Foreign:") {
		t.Fatalf("foreign without a capacity block: %v", s.Target.Labels)
	}
	for _, k := range c.ccalls {
		if k == ClusterWorkloadKinds[0] {
			t.Fatalf("workloads read without a capacity block: %v", c.ccalls)
		}
	}
	// the admission part is still there (it does not need a blocked pod)
	if s.Target.Labels[LabelAdmission] != "2" {
		t.Fatalf("admission %v", s.Target.Labels)
	}
	// another reason class (node selector) is no capacity block either
	c = clusterWorld()
	unschedulable(c.objs, "postgres-5d8f9c7b4-eeeee", "0/1 nodes are available: 1 node(s) didn't match Pod's node affinity/selector.")
	if s := clusterEnrich(t, c, true); s.Target.Labels[LabelForeign] != "0" {
		t.Fatalf("foreign with a node-selector block: %v", s.Target.Labels)
	}
}

// an old admission change, and parts the identity may not read: left out, no error
func TestClusterWideOldAndForbidden(t *testing.T) {
	c := clusterWorld()
	c.fail = map[string]bool{ClusterPolicyKinds[0]: true, ClusterWorkloadKinds[0]: true}
	s := clusterEnrich(t, c, true)
	l := s.Target.Labels
	if l[LabelForeign] != "0" || l[LabelAdmission] != "1" || l[LabelAdmissionObjs] != "MutatingWebhookConfiguration/inject" {
		t.Fatalf("labels %v", l)
	}
	if strings.Contains(s.Annotations[AnnotationState], "old-hook") {
		t.Fatal("an admission object written before the lookback is listed")
	}
}

func TestClusterWideBounded(t *testing.T) {
	c := clusterWorld()
	var many []map[string]any
	for i := 0; i < 8; i++ {
		many = append(many, obj("Job", "adhoc", "j"+string(rune('a'+i)), -10*time.Minute, "kubectl-create",
			map[string]any{"spec": jobSpec(1), "status": map[string]any{"active": i}}))
	}
	c.cluster[ClusterWorkloadKinds[0]] = many
	s := clusterEnrich(t, c, true)
	if s.Target.Labels[LabelForeign] != "8" || len(strings.Split(s.Target.Labels[LabelForeignObjects], "+")) != clusterMax ||
		!strings.HasPrefix(s.Target.Labels[LabelForeignObjects], "Job/adhoc/jh") {
		t.Fatalf("labels %v", s.Target.Labels)
	}
	if !strings.Contains(s.Annotations[AnnotationState], "+3 more foreign objects") {
		t.Fatalf("text:\n%s", s.Annotations[AnnotationState])
	}
}
