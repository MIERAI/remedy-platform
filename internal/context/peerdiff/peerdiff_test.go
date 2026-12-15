package peerdiff

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

var t0 = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

func ts(d time.Duration) string { return t0.Add(d).Format(time.RFC3339) }

// fake: a Getter over fixed objects per namespace (and nodes for GetCluster).
type fake struct {
	objs    map[string][]map[string]any // namespace → pods / replicasets / configmaps
	secrets map[string][]map[string]any
	nodes   []map[string]any
	calls   []string
}

func (f *fake) Get(_ context.Context, ns string, kinds ...string) ([]byte, error) {
	f.calls = append(f.calls, ns+":"+strings.Join(kinds, ","))
	switch kinds[0] {
	case "secrets":
		if f.secrets == nil {
			return nil, fmt.Errorf("forbidden")
		}
		return json.Marshal(map[string]any{"items": f.secrets[ns]})
	case "events":
		return json.Marshal(map[string]any{"items": []any{}})
	}
	return json.Marshal(map[string]any{"items": f.objs[ns]})
}

func (f *fake) GetCluster(_ context.Context, kinds ...string) ([]byte, error) {
	return json.Marshal(map[string]any{"items": f.nodes})
}

type podOpt struct {
	name, rs, node string
	env            []map[string]any
	created        time.Duration // relative to t0
	bad            bool          // crash-looping (restarted at t0-2m)
	ready          bool
	imageID        string
}

func mkPod(o podOpt) map[string]any {
	cs := map[string]any{"name": "app", "ready": o.ready, "imageID": "docker.io/x/app@sha256:" + nonEmpty(o.imageID, "aaaa1111")}
	if o.bad {
		cs["state"] = map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}
		cs["lastState"] = map[string]any{"terminated": map[string]any{"startedAt": ts(-3 * time.Minute), "finishedAt": ts(-2 * time.Minute), "reason": "Error"}}
	} else {
		cs["state"] = map[string]any{"running": map[string]any{"startedAt": ts(o.created + 10*time.Second)}}
	}
	hash := strings.TrimPrefix(o.rs, "api-")
	return map[string]any{
		"kind": "Pod",
		"metadata": map[string]any{"name": o.name, "creationTimestamp": ts(o.created),
			"labels":          map[string]any{"app": "api", "pod-template-hash": hash},
			"ownerReferences": []any{map[string]any{"kind": "ReplicaSet", "name": o.rs}}},
		"spec": map[string]any{"nodeName": o.node, "containers": []any{map[string]any{"name": "app", "image": "x/app:1", "env": o.env}}},
		"status": map[string]any{"phase": "Running",
			"conditions":        []any{map[string]any{"type": "Ready", "status": map[bool]string{true: "True", false: "False"}[o.ready]}},
			"containerStatuses": []any{cs}},
	}
}

func mkRS(name string) map[string]any {
	return map[string]any{"kind": "ReplicaSet", "metadata": map[string]any{"name": name, "labels": map[string]any{"pod-template-hash": strings.TrimPrefix(name, "api-")},
		"ownerReferences": []any{map[string]any{"kind": "Deployment", "name": "api"}}}}
}

func mkCM(name string, written time.Duration, data map[string]any) map[string]any {
	return map[string]any{"kind": "ConfigMap", "metadata": map[string]any{"name": name, "creationTimestamp": ts(-48 * time.Hour),
		"managedFields": []any{map[string]any{"time": ts(written)}}}, "data": data}
}

func lit(n, v string) map[string]any { return map[string]any{"name": n, "value": v} }

func cmRef(n, cm, key string) map[string]any {
	return map[string]any{"name": n, "valueFrom": map[string]any{"configMapKeyRef": map[string]any{"name": cm, "key": key}}}
}

func secRef(n, sec, key string) map[string]any {
	return map[string]any{"name": n, "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": sec, "key": key}}}
}

func deployment(env []map[string]any) map[string]any {
	return map[string]any{"kind": "Deployment", "metadata": map[string]any{"name": "api"},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{
			map[string]any{"name": "app", "image": "x/app:1", "env": env}}}}}}
}

func symptom() contract.Symptom {
	return contract.Symptom{ID: "s1", StartsAt: t0.Add(-5 * time.Minute), Labels: map[string]string{"alertname": "ErrorBudgetBurn"},
		Target: contract.Target{Kind: "k8s-workload", Name: "api", Namespace: "shop", Labels: map[string]string{"x": "y"}}}
}

func run(t *testing.T, f *fake, desired []map[string]any, sibs ...string) contract.Symptom {
	t.Helper()
	p := &Provider{Get: f, Namespaces: sibs, Now: func() time.Time { return t0 }}
	if desired != nil {
		p.Desired = func(context.Context, contract.Symptom) ([]map[string]any, error) { return desired, nil }
	}
	s := symptom()
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// A declared env value edited live: the new ReplicaSet's pod crash-loops, the old one serves. One difference (the
// node differs too, but placement does not count against it), the repository declares the healthy side → resync.
func TestEnvEditedLiveResync(t *testing.T) {
	f := &fake{objs: map[string][]map[string]any{"shop": {
		mkRS("api-old"), mkRS("api-new"),
		mkPod(podOpt{name: "api-old-a", rs: "api-old", node: "n1", env: []map[string]any{lit("WORK_TIME", "5s")}, created: -2 * time.Hour, ready: true}),
		mkPod(podOpt{name: "api-new-b", rs: "api-new", node: "n2", env: []map[string]any{lit("WORK_TIME", "45s")}, created: -10 * time.Minute, bad: true}),
	}}, secrets: map[string][]map[string]any{}}
	s := run(t, f, []map[string]any{deployment([]map[string]any{lit("WORK_TIME", "5s")})})
	l := s.Target.Labels
	want := map[string]string{LabelResult: "decisive", LabelKind: "env", LabelObject: "Deployment/api", LabelDeclared: "good",
		LabelAction: "resync", LabelWhere: "startup_config", LabelBad: "1", LabelGood: "1", LabelFrom: "namespace", "x": "y"}
	for k, v := range want {
		if l[k] != v {
			t.Errorf("%s = %q, want %q (labels %v)", k, l[k], v, l)
		}
	}
	doc := s.Annotations[Annotation]
	if !strings.Contains(doc, "env WORK_TIME of container app") || strings.Contains(doc, "45s") || strings.Contains(doc, "5s;") {
		t.Errorf("doc:\n%s", doc)
	}
	if strings.Contains(doc, "pod template revision") {
		t.Errorf("revision listed although a template field explains it:\n%s", doc)
	}
	vd, ok := Conclude(s, decide.VocabV02)
	if !ok {
		t.Fatal("no conclusion")
	}
	d := vd.Diagnosis
	if d.Fix == nil || d.Fix.Op != "resync" || d.Fix.Fields["kind"] != "Deployment" || d.Fix.Fields["name"] != "api" ||
		d.Conclusion.Category != "config_drift" || d.Conclusion.Layer != contract.L1Config || d.ReportOnly || d.Rule != RuleID ||
		d.Verify == nil || !strings.Contains(d.Verify.Query, `alertname="ErrorBudgetBurn"`) || d.Conclusion.CulpritObject != "Deployment/shop/api" ||
		vd.Confidence != 1 {
		t.Errorf("diagnosis %+v conclusion %+v", d, d.Conclusion)
	}
}

// A ConfigMap value changed live: same template, the crash-looping pod started after the write and read the new
// value, the healthy one started before it; the repository declares another value → resync of the ConfigMap.
func TestConfigMapEditedLiveResync(t *testing.T) {
	env := []map[string]any{cmRef("MODE", "app-config", "mode")}
	f := &fake{objs: map[string][]map[string]any{"shop": {
		mkRS("api-h1"), mkCM("app-config", -30*time.Minute, map[string]any{"mode": "broken"}),
		mkPod(podOpt{name: "api-h1-a", rs: "api-h1", node: "n1", env: env, created: -2 * time.Hour, ready: true}),
		mkPod(podOpt{name: "api-h1-b", rs: "api-h1", node: "n1", env: env, created: -20 * time.Minute, bad: true}),
	}}, secrets: map[string][]map[string]any{}}
	desired := []map[string]any{deployment(env), {"kind": "ConfigMap", "metadata": map[string]any{"name": "app-config"}, "data": map[string]any{"mode": "fast"}}}
	s := run(t, f, desired)
	l := s.Target.Labels
	if l[LabelResult] != "decisive" || l[LabelKind] != "config" || l[LabelObject] != "ConfigMap/app-config" || l[LabelAction] != "resync" {
		t.Fatalf("labels %v\n%s", l, s.Annotations[Annotation])
	}
	vd, ok := Conclude(s, decide.VocabV1)
	if !ok || vd.Diagnosis.Fix.Fields["kind"] != "ConfigMap" || !strings.Contains(vd.Diagnosis.Reason, "app-config") {
		t.Fatalf("%+v", vd)
	}
	for _, x := range []string{"broken", "fast"} {
		if strings.Contains(s.Annotations[Annotation], x) {
			t.Errorf("value %q printed", x)
		}
	}
	// the repository declares what the unhealthy pod read: a repository change, not a live edit → evidence only
	desired[1]["data"] = map[string]any{"mode": "broken"}
	s = run(t, f, desired)
	if s.Target.Labels[LabelDeclared] != "bad" || s.Target.Labels[LabelAction] != "" {
		t.Errorf("declared side: %v", s.Target.Labels)
	}
	if _, ok := Conclude(s, decide.VocabV1); ok {
		t.Error("concluded on a repository change")
	}
}

// The repository declares the unhealthy side (a commit rolled out a bad value): evidence only, no resync.
func TestRepositoryDeclaresBadSide(t *testing.T) {
	f := &fake{objs: map[string][]map[string]any{"shop": {
		mkRS("api-old"), mkRS("api-new"),
		mkPod(podOpt{name: "api-old-a", rs: "api-old", node: "n1", env: []map[string]any{lit("WORK_TIME", "5s")}, created: -2 * time.Hour, ready: true}),
		mkPod(podOpt{name: "api-new-b", rs: "api-new", node: "n1", env: []map[string]any{lit("WORK_TIME", "45s")}, created: -10 * time.Minute, bad: true}),
	}}}
	s := run(t, f, []map[string]any{deployment([]map[string]any{lit("WORK_TIME", "45s")})})
	if s.Target.Labels[LabelDeclared] != "bad" || s.Target.Labels[LabelAction] != "" {
		t.Fatalf("%v", s.Target.Labels)
	}
	if _, ok := Conclude(s, decide.VocabV1); ok {
		t.Error("concluded")
	}
	// without the repository: suspects only
	s = run(t, f, nil)
	if s.Target.Labels[LabelResult] != "decisive" || s.Target.Labels[LabelAction] != "" || s.Target.Labels[LabelDeclared] != "" {
		t.Fatalf("%v", s.Target.Labels)
	}
	if _, ok := Conclude(s, decide.VocabV1); ok {
		t.Error("concluded without a repository")
	}
}

// Two unhealthy pods on one node, a healthy one elsewhere, nothing else differs → node suspect, report-only.
func TestNodeSuspect(t *testing.T) {
	env := []map[string]any{lit("A", "1")}
	f := &fake{objs: map[string][]map[string]any{"shop": {
		mkRS("api-h1"),
		mkPod(podOpt{name: "api-h1-a", rs: "api-h1", node: "n1", env: env, created: -2 * time.Hour, bad: true}),
		mkPod(podOpt{name: "api-h1-b", rs: "api-h1", node: "n1", env: env, created: -2 * time.Hour, bad: true}),
		mkPod(podOpt{name: "api-h1-c", rs: "api-h1", node: "n2", env: env, created: -2 * time.Hour, ready: true}),
	}}}
	s := run(t, f, []map[string]any{deployment(env)})
	l := s.Target.Labels
	if l[LabelResult] != "decisive" || l[LabelKind] != "node" || l[LabelObject] != "Node/n1" || l[LabelAction] != "report" ||
		!strings.Contains(l[LabelNodeWhy], "several_target_pods") {
		t.Fatalf("%v\n%s", l, s.Annotations[Annotation])
	}
	vd, ok := Conclude(s, decide.VocabV03)
	d := vd.Diagnosis
	if !ok || d.Fix != nil || !d.ReportOnly || d.Conclusion.Layer != contract.L0NoFix || d.Conclusion.Where != "node_component" ||
		d.Target.Kind != "Node" || d.Conclusion.CulpritObject != "Node/-/n1" {
		t.Fatalf("%+v %+v", d, d.Conclusion)
	}
}

// One unhealthy and one healthy pod on two nodes, nothing else differs: two pods on two nodes always differ in their
// node: not decisive unless the node itself says something.
func TestNodeUncorroborated(t *testing.T) {
	env := []map[string]any{lit("A", "1")}
	f := &fake{objs: map[string][]map[string]any{"shop": {
		mkRS("api-h1"),
		mkPod(podOpt{name: "api-h1-a", rs: "api-h1", node: "n1", env: env, created: -2 * time.Hour, bad: true}),
		mkPod(podOpt{name: "api-h1-c", rs: "api-h1", node: "n2", env: env, created: -2 * time.Hour, ready: true}),
	}}, nodes: []map[string]any{{"metadata": map[string]any{"name": "n1"}, "status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}}}
	s := run(t, f, nil)
	if s.Target.Labels[LabelResult] != "suspects" || !strings.Contains(s.Annotations[Annotation], "nothing corroborating") {
		t.Fatalf("%v\n%s", s.Target.Labels, s.Annotations[Annotation])
	}
	if _, ok := Conclude(s, decide.VocabV03); ok {
		t.Error("concluded")
	}
	// the node reports memory pressure → corroborated
	f.nodes[0]["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}, map[string]any{"type": "MemoryPressure", "status": "True"}}}
	s = run(t, f, nil)
	if s.Target.Labels[LabelAction] != "report" || s.Target.Labels[LabelNodeWhy] != "node_memorypressure" {
		t.Fatalf("%v", s.Target.Labels)
	}
}

// No healthy peer anywhere: no document, no conclusion.
func TestNoHealthyPeer(t *testing.T) {
	f := &fake{objs: map[string][]map[string]any{"shop": {
		mkRS("api-h1"),
		mkPod(podOpt{name: "api-h1-a", rs: "api-h1", node: "n1", created: -2 * time.Hour, bad: true}),
		mkPod(podOpt{name: "api-h1-b", rs: "api-h1", node: "n2", created: -2 * time.Hour, bad: true}),
	}}}
	s := run(t, f, nil)
	if s.Target.Labels[LabelResult] != "no_peer" || s.Annotations[Annotation] != "" {
		t.Fatalf("%v %q", s.Target.Labels, s.Annotations[Annotation])
	}
	if _, ok := Conclude(s, decide.VocabV1); ok {
		t.Error("concluded")
	}
	// all healthy: nothing to compare
	f.objs["shop"] = []map[string]any{mkRS("api-h1"), mkPod(podOpt{name: "api-h1-a", rs: "api-h1", node: "n1", created: -2 * time.Hour, ready: true})}
	if s = run(t, f, nil); s.Target.Labels[LabelResult] != "no_bad" || s.Annotations[Annotation] != "" {
		t.Fatalf("%v", s.Target.Labels)
	}
}

// Healthy peers from a sibling namespace when the own namespace has none.
func TestSiblingNamespacePeers(t *testing.T) {
	f := &fake{objs: map[string][]map[string]any{
		"shop":   {mkRS("api-h1"), mkPod(podOpt{name: "api-h1-a", rs: "api-h1", node: "n1", env: []map[string]any{lit("WORK_TIME", "45s")}, created: -time.Hour, bad: true})},
		"shop-b": {mkRS("api-h2"), mkPod(podOpt{name: "api-h2-a", rs: "api-h2", node: "n1", env: []map[string]any{lit("WORK_TIME", "5s")}, created: -time.Hour, ready: true})},
	}}
	s := run(t, f, []map[string]any{deployment([]map[string]any{lit("WORK_TIME", "5s")})}, "shop-b")
	l := s.Target.Labels
	if l[LabelFrom] != "siblings" || l[LabelGood] != "1" || l[LabelKind] != "env" || l[LabelAction] != "resync" {
		t.Fatalf("%v\n%s", l, s.Annotations[Annotation])
	}
	// sibling namespaces are not read when the own namespace has a healthy peer
	f.calls = nil
	f.objs["shop"] = append(f.objs["shop"], mkPod(podOpt{name: "api-h1-b", rs: "api-h1", node: "n1", env: []map[string]any{lit("WORK_TIME", "45s")}, created: -time.Hour, ready: true}))
	run(t, f, nil, "shop-b")
	for _, c := range f.calls {
		if strings.HasPrefix(c, "shop-b:") {
			t.Errorf("read the sibling: %v", f.calls)
		}
	}
}

// Several objects differ (an env value of the template and a ConfigMap read): no single decisive difference.
func TestManyDiffs(t *testing.T) {
	f := &fake{objs: map[string][]map[string]any{"shop": {
		mkRS("api-old"), mkRS("api-new"), mkCM("app-config", -30*time.Minute, map[string]any{"mode": "x"}),
		mkPod(podOpt{name: "api-old-a", rs: "api-old", node: "n1", env: []map[string]any{lit("WORK_TIME", "5s"), cmRef("MODE", "app-config", "mode")}, created: -2 * time.Hour, ready: true}),
		mkPod(podOpt{name: "api-new-b", rs: "api-new", node: "n1", env: []map[string]any{lit("WORK_TIME", "45s"), cmRef("MODE", "app-config", "mode")}, created: -10 * time.Minute, bad: true}),
	}}}
	s := run(t, f, []map[string]any{deployment([]map[string]any{lit("WORK_TIME", "5s"), cmRef("MODE", "app-config", "mode")})})
	if s.Target.Labels[LabelResult] != "suspects" || s.Target.Labels[LabelSuspects] != "2" || !strings.Contains(s.Annotations[Annotation], "several objects differ") {
		t.Fatalf("%v\n%s", s.Target.Labels, s.Annotations[Annotation])
	}
	if _, ok := Conclude(s, decide.VocabV1); ok {
		t.Error("concluded")
	}
	// more than MaxObjectFields fields of one template: not decisive either
	var bad, good []map[string]any
	for i := 0; i <= MaxObjectFields; i++ {
		bad = append(bad, lit(fmt.Sprintf("V%d", i), "b"))
		good = append(good, lit(fmt.Sprintf("V%d", i), "g"))
	}
	f.objs["shop"] = []map[string]any{mkRS("api-old"), mkRS("api-new"),
		mkPod(podOpt{name: "api-old-a", rs: "api-old", node: "n1", env: good, created: -2 * time.Hour, ready: true}),
		mkPod(podOpt{name: "api-new-b", rs: "api-new", node: "n1", env: bad, created: -10 * time.Minute, bad: true})}
	if s = run(t, f, []map[string]any{deployment(good)}); s.Target.Labels[LabelResult] != "suspects" {
		t.Fatalf("%v", s.Target.Labels)
	}
}

// Only normal differences (pod name, start time; same template, same node): nothing is a suspect, no document.
func TestNormalDifferencesOnly(t *testing.T) {
	env := []map[string]any{lit("A", "1")}
	f := &fake{objs: map[string][]map[string]any{"shop": {
		mkRS("api-h1"),
		mkPod(podOpt{name: "api-h1-a", rs: "api-h1", node: "n1", env: env, created: -3 * time.Hour, ready: true}),
		mkPod(podOpt{name: "api-h1-b", rs: "api-h1", node: "n1", env: env, created: -20 * time.Minute, bad: true}),
	}}}
	s := run(t, f, nil)
	if s.Target.Labels[LabelResult] != "none" || s.Target.Labels[LabelSuspects] != "0" || s.Annotations[Annotation] != "" {
		t.Fatalf("%v\n%s", s.Target.Labels, s.Annotations[Annotation])
	}
	// a different image digest behind the same tag is a suspect, but nothing to act on
	f.objs["shop"][2] = mkPod(podOpt{name: "api-h1-b", rs: "api-h1", node: "n1", env: env, created: -20 * time.Minute, bad: true, imageID: "bbbb2222"})
	s = run(t, f, nil)
	if s.Target.Labels[LabelKind] != "digest" || s.Target.Labels[LabelObject] != "" || s.Target.Labels[LabelAction] != "" {
		t.Fatalf("%v", s.Target.Labels)
	}
	if _, ok := Conclude(s, decide.VocabV1); ok {
		t.Error("concluded on a digest")
	}
}

// Secret values (and literal env values) never leave the package: not in labels, the document, the conclusion —
// neither the value, its base64, nor its hash.
func TestSecretSafety(t *testing.T) {
	const secret, literal = "hunter2-SECRET-VALUE", "s3cr3t-literal-VALUE"
	env := []map[string]any{secRef("DB_PASSWORD", "db", "password")}
	f := &fake{objs: map[string][]map[string]any{"shop": {
		mkRS("api-h1"),
		mkPod(podOpt{name: "api-h1-a", rs: "api-h1", node: "n1", env: env, created: -2 * time.Hour, ready: true}),
		mkPod(podOpt{name: "api-h1-b", rs: "api-h1", node: "n1", env: env, created: -20 * time.Minute, bad: true}),
	}}, secrets: map[string][]map[string]any{"shop": {{"metadata": map[string]any{"name": "db", "creationTimestamp": ts(-48 * time.Hour),
		"managedFields": []any{map[string]any{"time": ts(-30 * time.Minute)}},
		"annotations":   map[string]any{"kubectl.kubernetes.io/last-applied-configuration": `{"data":{"password":"` + base64.StdEncoding.EncodeToString([]byte(secret)) + `"}}`}},
		"data": map[string]any{"password": base64.StdEncoding.EncodeToString([]byte(secret))}}}}}
	desired := []map[string]any{deployment(env), {"kind": "Secret", "metadata": map[string]any{"name": "db"}, "stringData": map[string]any{"password": literal}}}
	s := run(t, f, desired)
	if s.Target.Labels[LabelObject] != "Secret/db" || s.Target.Labels[LabelAction] != "resync" {
		t.Fatalf("%v\n%s", s.Target.Labels, s.Annotations[Annotation])
	}
	vd, ok := Conclude(s, decide.VocabV02)
	if !ok {
		t.Fatal("no conclusion")
	}
	out, _ := json.Marshal([]any{s, vd})
	for _, x := range []string{secret, literal, base64.StdEncoding.EncodeToString([]byte(secret)), hashOf(secret), hashOf(literal), hashOf(secret)[:8]} {
		if strings.Contains(string(out), x) {
			t.Errorf("%q leaked:\n%s", x, out)
		}
	}
	// literal env values: same check
	f.objs["shop"] = []map[string]any{mkRS("api-old"), mkRS("api-new"),
		mkPod(podOpt{name: "api-old-a", rs: "api-old", node: "n1", env: []map[string]any{lit("TOKEN", "fine")}, created: -2 * time.Hour, ready: true}),
		mkPod(podOpt{name: "api-new-b", rs: "api-new", node: "n1", env: []map[string]any{lit("TOKEN", literal)}, created: -10 * time.Minute, bad: true})}
	s = run(t, f, []map[string]any{deployment([]map[string]any{lit("TOKEN", "fine")})})
	vd, _ = Conclude(s, decide.VocabV02)
	out, _ = json.Marshal([]any{s, vd})
	for _, x := range []string{literal, hashOf(literal), "fine"} {
		if strings.Contains(string(out), x) {
			t.Errorf("%q leaked:\n%s", x, out)
		}
	}
	// Secrets not readable: their values are never a difference
	f.secrets = nil
	f.objs["shop"] = []map[string]any{mkRS("api-h1"),
		mkPod(podOpt{name: "api-h1-a", rs: "api-h1", node: "n1", env: env, created: -2 * time.Hour, ready: true}),
		mkPod(podOpt{name: "api-h1-b", rs: "api-h1", node: "n1", env: env, created: -20 * time.Minute, bad: true})}
	if s = run(t, f, desired); s.Target.Labels[LabelResult] != "none" {
		t.Errorf("%v", s.Target.Labels)
	}
}

// Targets the provider does not handle are left alone (no labels at all).
func TestNotAWorkload(t *testing.T) {
	p := &Provider{Get: &fake{}}
	s := contract.Symptom{Target: contract.Target{Kind: "factory-api", Name: "x"}}
	if err := p.Enrich(context.Background(), &s); err != nil || s.Target.Labels != nil || s.Annotations != nil {
		t.Fatalf("%v %+v", err, s)
	}
}

// The stage's abstention carries why, from the Provider's labels alone.
func TestStageAbstainReasons(t *testing.T) {
	for _, c := range []struct {
		labels map[string]string
		reason string
	}{
		{nil, "症状上没有同伴比较的结果"},
		{map[string]string{LabelResult: "no_bad"}, "没有不健康的 pod"},
		{map[string]string{LabelResult: "no_peer"}, "没有健康的同伴"},
		{map[string]string{LabelResult: "none"}, "不健康的 pod 和健康的同伴之间没有能区分两边的不同"},
		{map[string]string{LabelResult: "suspects", LabelSuspects: "3"}, "3 处可疑的不同, 没有一处是决定性的"},
		{map[string]string{LabelResult: "decisive", LabelKind: "env", LabelObject: ""}, "决定性的不同(env)不在能操作的对象上"},
		{map[string]string{LabelResult: "decisive", LabelKind: "env", LabelObject: "Deployment/api"},
			"决定性的不同(env, 在 Deployment/api), 但仓库没有声明健康的一边(声明: unknown)"},
		{map[string]string{LabelResult: "decisive", LabelKind: "env", LabelObject: "Deployment/api", LabelDeclared: "bad"},
			"决定性的不同(env, 在 Deployment/api), 但仓库没有声明健康的一边(声明: bad)"},
		{map[string]string{LabelResult: "decisive", LabelKind: "serviceaccount", LabelObject: "ServiceAccount/api", LabelDeclared: "good"},
			"决定性的不同(serviceaccount, 在 ServiceAccount/api), 但这种对象不能重新同步"},
		{map[string]string{LabelResult: "odd"}, "未知的同伴比较结果 odd"},
	} {
		s := contract.Symptom{ID: "s", Target: contract.Target{Namespace: "ns", Name: "api", Labels: c.labels}}
		d, ok := Stage(decide.VocabV1)(s)
		if ok || d.Reason != c.reason || d.Conclusion != nil || d.ID != "" {
			t.Errorf("%v: %v %+v", c.labels, ok, d)
		}
	}
}
