package deploc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/context/recentchange"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

var start = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)

// ---- the repository: web → api (env URL) → postgres (a Secret's URI); web → postgres too (fan-in)

func dep(name string, env ...map[string]any) map[string]any {
	e := []any{}
	for _, x := range env {
		e = append(e, x)
	}
	return map[string]any{"kind": "Deployment", "metadata": map[string]any{"name": name}, "spec": map[string]any{
		"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"app": name}},
			"spec": map[string]any{"containers": []any{map[string]any{"name": name, "env": e}}}}}}
}

func svc(name, app string) map[string]any {
	return map[string]any{"kind": "Service", "metadata": map[string]any{"name": name}, "spec": map[string]any{"selector": map[string]any{"app": app}}}
}

func repo() []map[string]any {
	return []map[string]any{
		dep("web", map[string]any{"name": "API_URL", "value": "http://api:8080"},
			map[string]any{"name": "DATABASE_URL", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "db", "key": "uri"}}}),
		dep("api", map[string]any{"name": "DATABASE_URL", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "db", "key": "uri"}}}),
		dep("postgres"), dep("worker"),
		svc("api", "api"), svc("postgres", "postgres"), svc("worker", "worker"),
		{"kind": "Secret", "metadata": map[string]any{"name": "db"},
			"data": map[string]any{"uri": base64.StdEncoding.EncodeToString([]byte("postgres://app:s3cr3t@postgres:5432/app"))}},
	}
}

// ---- the live namespace

type liveObj map[string]any

func workload(name string, replicas, ready int) liveObj {
	return liveObj{"kind": "Deployment", "metadata": map[string]any{"name": name},
		"spec":   map[string]any{"replicas": replicas, "selector": map[string]any{"matchLabels": map[string]any{"app": name}}},
		"status": map[string]any{"readyReplicas": ready}}
}

func pod(name, app, phase string, status map[string]any) liveObj {
	st := map[string]any{"phase": phase}
	for k, v := range status {
		st[k] = v
	}
	return liveObj{"kind": "Pod", "metadata": map[string]any{"name": name, "labels": map[string]any{"app": app}}, "status": st}
}

func endpoints(name string, n int) liveObj {
	addrs := []any{}
	for i := 0; i < n; i++ {
		addrs = append(addrs, map[string]any{"ip": fmt.Sprintf("10.0.0.%d", i+1)})
	}
	return liveObj{"kind": "Endpoints", "metadata": map[string]any{"name": name}, "subsets": []any{map[string]any{"addresses": addrs}}}
}

func unschedulable() map[string]any {
	return map[string]any{"conditions": []any{map[string]any{"type": "PodScheduled", "status": "False", "reason": "Unschedulable"}}}
}

func waiting(reason string) map[string]any {
	return map[string]any{"containerStatuses": []any{map[string]any{"state": map[string]any{"waiting": map[string]any{"reason": reason}}}}}
}

func restarted(at time.Time) map[string]any {
	return map[string]any{"containerStatuses": []any{map[string]any{"state": map[string]any{"running": map[string]any{}},
		"lastState": map[string]any{"terminated": map[string]any{"finishedAt": at.Format(time.RFC3339)}}}}}
}

type fakeLive struct {
	items []liveObj
	err   error
	kinds []string
}

func (f *fakeLive) Get(_ context.Context, _ string, kinds ...string) ([]byte, error) {
	f.kinds = kinds
	if f.err != nil {
		return nil, f.err
	}
	return json.Marshal(map[string]any{"items": f.items})
}

// web is up but alerting (its SLO), api is not ready because postgres is down, postgres cannot be scheduled (a commit
// pinned it to a node that does not exist)
func brokenDB() *fakeLive {
	return &fakeLive{items: []liveObj{
		workload("web", 2, 2), pod("web-1", "web", "Running", nil), pod("web-2", "web", "Running", nil),
		workload("api", 2, 0), pod("api-1", "api", "Running", restarted(start.Add(time.Minute))),
		workload("postgres", 1, 0), pod("postgres-0", "postgres", "Pending", unschedulable()),
		workload("worker", 1, 1),
		endpoints("api", 0), endpoints("postgres", 0), endpoints("worker", 1),
	}}
}

type dirForge struct{}

func (dirForge) Checkout(context.Context, string) (string, error) {
	return os.MkdirTemp("", "deploc-test-")
}

type fakeProm struct {
	probes, alerts []prometheus.Sample
	err            error
	exprs          []string
}

func (f *fakeProm) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	f.exprs = append(f.exprs, expr)
	if f.err != nil {
		return nil, f.err
	}
	if strings.HasPrefix(expr, "ALERTS") {
		return f.alerts, nil
	}
	return f.probes, nil
}

func provider(l *fakeLive) *Provider {
	return &Provider{Forge: dirForge{}, Live: l,
		Render: func(string, string, string) ([]map[string]any, error) { return repo(), nil }}
}

func sym() contract.Symptom {
	return contract.Symptom{ID: "inc-1", Kind: "availability-burn", StartsAt: start,
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web", Repo: "/repo", Labels: map[string]string{"x": "y"}}}
}

func TestEnrichDecisive(t *testing.T) {
	l := brokenDB()
	s := sym()
	if err := provider(l).Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	got := s.Target.Labels
	want := map[string]string{"x": "y", LabelVerdict: VerdictSuspect, LabelSuspect: "Deployment/postgres", LabelPath: "web>postgres",
		LabelSignals: "no_endpoints+not_ready+unschedulable", LabelUnhealthy: "web+api+postgres", LabelCandidates: "postgres",
		LabelHealthyOn: "none", LabelChange: "", LabelCommit: "", LabelPaths: ""}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("labels\n got %v\nwant %v", got, want)
	}
	if !reflect.DeepEqual(l.kinds, LiveKinds) {
		t.Errorf("kinds %v", l.kinds)
	}
	doc := s.Annotations[Annotation]
	for _, w := range []string{"Dependency graph of web", "web → api (env API_URL → Service api)",
		"web → postgres (env DATABASE_URL (Secret db key uri) → Service postgres)",
		"Deployment api: unhealthy: no_endpoints, not_ready, restarts", "Deployment postgres: unhealthy: no_endpoints, not_ready, unschedulable",
		"Localization (the deepest unhealthy workload whose dependencies are healthy): postgres — path web → postgres. The alert on web is a symptom of it."} {
		if !strings.Contains(doc, w) {
			t.Errorf("document lacks %q:\n%s", w, doc)
		}
	}
	if strings.Contains(doc, "s3cr3t") || strings.Contains(doc, "postgres://") || strings.Contains(doc, "worker") {
		t.Fatalf("document: a value leaked or an unrelated workload:\n%s", doc)
	}
}

// Restarts long before the symptom (a reset) are not a signal; the same restart after the start is.
func TestRestartWindow(t *testing.T) {
	for _, c := range []struct {
		at   time.Time
		want bool
	}{{start.Add(-time.Hour), false}, {start.Add(-RestartWindow + time.Second), true}, {start.Add(time.Minute), true}} {
		sigs := podSignals(mustObj(t, pod("p", "a", "Running", restarted(c.at))), start.Add(-RestartWindow))
		if got := strings.Join(sigs, ",") == SigRestarts; got != c.want {
			t.Errorf("restart at %v: %v", c.at, sigs)
		}
	}
	for reason, want := range map[string]string{"CrashLoopBackOff": SigCrashLoop, "ImagePullBackOff": SigImagePull,
		"CreateContainerConfigError": SigConfigError, "ContainerCreating": ""} {
		if got := strings.Join(podSignals(mustObj(t, pod("p", "a", "Pending", waiting(reason))), start), ","); got != want {
			t.Errorf("%s: %q", reason, got)
		}
	}
}

func mustObj(t *testing.T, o liveObj) obj {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"items": []any{o}})
	l, err := parseLive(b)
	if err != nil || len(l.pods) != 1 {
		t.Fatalf("%v %v", l, err)
	}
	return l.pods[0]
}

func TestEnrichAbstains(t *testing.T) {
	// a dependency declared but gone from the cluster, another scaled to zero: both direct dependencies of web, neither
	// depends on the other → tie (the document says so, no suspect)
	l := &fakeLive{items: []liveObj{workload("web", 2, 2), workload("api", 0, 0)}}
	p := provider(l)
	p.Render = func(string, string, string) ([]map[string]any, error) {
		return []map[string]any{dep("web", map[string]any{"name": "API_URL", "value": "http://api:8080"}, map[string]any{"name": "DB_HOST", "value": "postgres"}),
			dep("api"), dep("postgres"), svc("api", "api"), svc("postgres", "postgres")}, nil
	}
	s := sym()
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if l := s.Target.Labels; l[LabelVerdict] != VerdictTie || l[LabelCandidates] != "api+postgres" || l[LabelSuspect] != "none" {
		t.Fatalf("labels %v", l)
	}
	if doc := s.Annotations[Annotation]; !strings.Contains(doc, "none: api, postgres are unhealthy and none depends on another") ||
		!strings.Contains(doc, "Deployment api: unhealthy: scaled_to_zero") || !strings.Contains(doc, "Deployment postgres: unhealthy: missing") {
		t.Fatalf("doc:\n%s", doc)
	}
	if _, ok := (Stage{}).Conclude(s); ok {
		t.Fatal("a conclusion from a tie")
	}

	// no live state: labels say so, the error is returned (the orchestrator logs it), no document
	s = sym()
	err := provider(&fakeLive{err: errors.New("forbidden")}).Enrich(context.Background(), &s)
	if err == nil || s.Target.Labels[LabelVerdict] != VerdictNoHealth || s.Annotations[Annotation] != "" {
		t.Fatalf("%v %v %v", err, s.Target.Labels, s.Annotations)
	}

	// the target depends on nothing / is not in the repository: labels only
	for name, objs := range map[string][]map[string]any{VerdictNoDeps: {dep("web")}, VerdictNoGraph: {dep("other")}} {
		p := provider(brokenDB())
		p.Render = func(string, string, string) ([]map[string]any, error) { return objs, nil }
		s := sym()
		if err := p.Enrich(context.Background(), &s); err != nil || s.Target.Labels[LabelVerdict] != name || s.Annotations != nil {
			t.Errorf("%s: %v %v %v", name, err, s.Target.Labels, s.Annotations)
		}
	}
}

func TestEnrichLeavesOthersAlone(t *testing.T) {
	p := provider(brokenDB())
	for _, s := range []contract.Symptom{
		{Kind: "x", StartsAt: start, Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web"}},            // no repo
		{Kind: "x", Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web", Repo: "/r"}},                 // no start
		{Kind: "x", StartsAt: start, Target: contract.Target{Kind: "factory-api", Namespace: "shop", Name: "web", Repo: "/r"}}, // not a workload
	} {
		before := fmt.Sprint(s)
		if err := p.Enrich(context.Background(), &s); err != nil || fmt.Sprint(s) != before {
			t.Errorf("changed %v (%v)", s, err)
		}
	}
}

// Prometheus: probe failures and firing alerts make an otherwise healthy-looking node unhealthy; a failing source
// leaves them out and says so.
func TestEnrichPrometheus(t *testing.T) {
	l := &fakeLive{items: []liveObj{workload("web", 2, 2), workload("api", 1, 1), pod("api-1", "api", "Running", nil), workload("postgres", 1, 1),
		pod("postgres-0", "postgres", "Running", nil), endpoints("api", 1), endpoints("postgres", 1)}}
	prom := &fakeProm{
		probes: []prometheus.Sample{{Labels: map[string]string{"pod": "api-1"}, Value: 3}},
		alerts: []prometheus.Sample{{Labels: map[string]string{"alertname": "KubePodNotReady", "pod": "postgres-0", "service": "kube-state-metrics"}},
			{Labels: map[string]string{"alertname": "X", "app": "unrelated"}}},
	}
	p := provider(l)
	p.Prom = prom
	s := sym()
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if l := s.Target.Labels; l[LabelVerdict] != VerdictSuspect || l[LabelSuspect] != "Deployment/postgres" || l[LabelSignals] != "alert" {
		t.Fatalf("labels %v", l)
	}
	if len(prom.exprs) != 2 || !strings.Contains(prom.exprs[0], `namespace="shop"`) || !strings.Contains(prom.exprs[1], `ALERTS{alertstate="firing",namespace="shop"}`) {
		t.Errorf("queries %v", prom.exprs)
	}
	prom.err, prom.exprs = errors.New("down"), nil
	s = sym()
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if l := s.Target.Labels; l[LabelVerdict] != VerdictSelf || !strings.Contains(s.Annotations[Annotation], "probe failures and alerts could not be read: down") {
		t.Fatalf("labels %v\n%s", l, s.Annotations[Annotation])
	}
}

// promRC: a rollout of postgres 9 minutes before the symptom (pods started then, a ReplicaSet created then).
type promRC struct{}

func (promRC) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	switch {
	case !strings.Contains(expr, "postgres"):
		return nil, nil
	case strings.HasPrefix(expr, "max by (replicaset)"):
		return []prometheus.Sample{{Labels: map[string]string{"replicaset": "postgres-abc"}, Value: float64(start.Add(-9 * time.Minute).Unix())}}, nil
	case strings.HasPrefix(expr, "min by"):
		return []prometheus.Sample{{Labels: map[string]string{"container": "postgres", "image": "postgres:1"}, Value: float64(start.Add(-9 * time.Minute).Unix())}}, nil
	}
	return []prometheus.Sample{{Labels: map[string]string{"container": "postgres", "image": "postgres:1"}, Value: 1}}, nil
}

// The suspect's repository commit and its rollout: labels and the document; the stage then concludes gitops_change and
// records that the revert is a human's (revert-change has no workload field).
func TestEnrichSuspectChangeAndStage(t *testing.T) {
	p := provider(brokenDB())
	p.Changes = recentchange.New(promRC{}, 0)
	p.RepoFacts = func(_, _, name string, _ time.Time) map[string]string {
		if name != "postgres" {
			return map[string]string{contract.LabelRepoCommit: "none"}
		}
		return map[string]string{contract.LabelRepoCommit: "abcdef123456", contract.LabelRepoCommitLead: "600",
			contract.LabelRepoCommitSubject: "pin postgres", contract.LabelRepoCommitFiles: "base/postgres.yaml", contract.LabelRepoCommitPaths: "nodeSelector"}
	}
	s := sym()
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	l := s.Target.Labels
	if l[LabelChange] != "1" || l[LabelCommit] != "abcdef123456" || l[LabelPaths] != "nodeSelector" {
		t.Fatalf("labels %v", l)
	}
	if doc := s.Annotations[Annotation]; !strings.Contains(doc, "Recent change of postgres:\n  ") || !strings.Contains(doc, "abcdef123456") {
		t.Fatalf("doc:\n%s", doc)
	}
	now := start.Add(5 * time.Minute)
	d, ok := Stage{Vocab: decide.VocabV02, Now: func() time.Time { return now }}.Conclude(s)
	if !ok {
		t.Fatal("no conclusion")
	}
	c := d.Conclusion
	if c.Where != "scheduling" || c.Category != "scheduling_failure" || c.Origin != "gitops_change" || c.OriginSource != axisrules.SourceRepo ||
		c.CulpritObject != "Deployment/shop/postgres" || c.Layer != contract.L1Config {
		t.Fatalf("conclusion %+v", c)
	}
	if !d.ReportOnly || d.Fix != nil || d.Mitigation != nil || d.Rule != RuleID || d.By != "rule" || d.ID != "inc-1/rule/dep-localization" {
		t.Fatalf("diagnosis %+v", d)
	}
	if d.Target == nil || d.Target.Name != "postgres" || d.Target.Namespace != "shop" || d.Target.Repo != "/repo" {
		t.Fatalf("target %+v", d.Target)
	}
	if !strings.Contains(d.Reason, "abcdef123456") || len(d.Hypotheses) != 1 || len(d.Hypotheses[0].Claims) != 4 {
		t.Fatalf("reason %q / hypotheses %+v", d.Reason, d.Hypotheses)
	}
	// a commit whose fields the place cannot come from is not the origin
	s.Target.Labels[LabelPaths] = "containers[postgres].livenessProbe.httpGet.path"
	if d, _ := (Stage{}).Conclude(s); d.Conclusion.Origin != "unknown" || d.Conclusion.CulpritObject != "" || strings.Contains(d.Reason, "abcdef") {
		t.Fatalf("%+v %q", d.Conclusion, d.Reason)
	}
	// the place as the caller sees it
	if d, _ := (Stage{Where: "caller"}).Conclude(s); d.Conclusion.Where != "dependency" || d.Conclusion.Category != "dependency_failure" {
		t.Fatalf("%+v", d.Conclusion)
	}
}

func TestStageAbstains(t *testing.T) {
	for _, c := range []struct {
		labels map[string]string
		reason string
	}{
		{nil, "症状上没有依赖定位的结果"},
		{map[string]string{LabelVerdict: VerdictSelf, LabelSuspect: "Deployment/web"}, "定位结论是 self, 不是唯一的上游嫌疑"},
		{map[string]string{LabelVerdict: VerdictCycle, LabelSuspect: "none"}, "定位结论是 cycle, 不是唯一的上游嫌疑"},
		{map[string]string{LabelVerdict: VerdictUnobserved, LabelSuspect: "Deployment/db"}, "定位结论是 unobserved, 不是唯一的上游嫌疑"},
		{map[string]string{LabelVerdict: VerdictSuspect, LabelSuspect: "Deployment/web"}, `嫌疑对象 "Deployment/web" 无效或就是告警的 workload 本身`}, // the target itself
		{map[string]string{LabelVerdict: VerdictSuspect, LabelSuspect: "none"}, `嫌疑对象 "none" 无效或就是告警的 workload 本身`},
	} {
		s := sym()
		s.Target.Labels = c.labels
		if d, ok := (Stage{}).Conclude(s); ok || d.Reason != c.reason || !reflect.DeepEqual(d, contract.Diagnosis{Reason: c.reason}) {
			t.Errorf("%v: %v %+v", c.labels, ok, d)
		}
	}
	// a healthy-looking node on the path: medium confidence in the reason
	s := sym()
	s.Target.Labels = map[string]string{LabelVerdict: VerdictSuspect, LabelSuspect: "Deployment/db", LabelSignals: "crashloop", LabelPath: "web>api>db", LabelHealthyOn: "api"}
	d, ok := (Stage{}).Conclude(s)
	if !ok || !strings.Contains(d.Reason, "0.7") || d.Conclusion.Where != "dependency" || d.Conclusion.Origin != "unknown" {
		t.Fatalf("%v %+v %q", ok, d.Conclusion, d.Reason)
	}
}

func TestConfigCheck(t *testing.T) {
	var none *Config
	if err := none.Check(false, false); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		c      Config
		ks, ws bool
		ok     bool
	}{
		{Config{}, true, true, true},
		{Config{Where: "caller", MaxDepth: 2, MaxNodes: 6}, true, true, true},
		{Config{}, false, true, false},
		{Config{}, true, false, false},
		{Config{Where: "x"}, true, true, false},
		{Config{MaxDepth: 9}, true, true, false},
		{Config{MaxNodes: -1}, true, true, false},
	} {
		if err := c.c.Check(c.ks, c.ws); (err == nil) != c.ok {
			t.Errorf("%+v ks=%v ws=%v: %v", c.c, c.ks, c.ws, err)
		}
	}
}

// An external dependency without ready endpoints: the Service is the culprit, its place dependency.
func TestStageExternal(t *testing.T) {
	s := sym()
	s.Target.Labels = map[string]string{LabelVerdict: VerdictSuspect, LabelSuspect: "Service/payments", LabelSignals: "no_endpoints", LabelPath: "web>payments"}
	d, ok := (Stage{Vocab: decide.VocabV03}).Conclude(s)
	if !ok || d.Target.Kind != "Service" || d.Target.Name != "payments" || d.Conclusion.Where != "dependency" || d.Conclusion.CulpritObject != "Service/shop/payments" {
		t.Fatalf("%v %+v %+v", ok, d.Target, d.Conclusion)
	}
}
