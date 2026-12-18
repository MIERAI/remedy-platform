package upstream

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/context/recentchange"
	"github.com/MIERAI/remedy-platform/internal/context/workloadspec"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

var start = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)

func dep(name string, env ...map[string]any) map[string]any {
	return map[string]any{"kind": "Deployment", "metadata": map[string]any{"name": name}, "spec": map[string]any{
		"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"app": name}},
			"spec": map[string]any{"containers": []any{map[string]any{"name": name, "env": toAny(env)}}}}}}
}

func toAny(xs []map[string]any) []any {
	out := []any{}
	for _, x := range xs {
		out = append(out, x)
	}
	return out
}

func svc(name, app string) map[string]any {
	return map[string]any{"kind": "Service", "metadata": map[string]any{"name": name}, "spec": map[string]any{"selector": map[string]any{"app": app}}}
}

func env(name, value string) map[string]any { return map[string]any{"name": name, "value": value} }

func secretRef(name, secret, key string) map[string]any {
	return map[string]any{"name": name, "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": secret, "key": key}}}
}

// web → api (env URL) and → postgres (a Secret's URI); api → cache (host:port); worker is nobody's dependency
func world() []map[string]any {
	return []map[string]any{
		dep("web", env("API_URL", "http://api:8080"), secretRef("DATABASE_URL", "db", "uri"), env("MODE", "api")),
		dep("api", env("CACHE", "cache:6379")),
		dep("postgres"), dep("cache"), dep("worker"),
		svc("api", "api"), svc("postgres", "postgres"), svc("cache", "cache"), svc("worker", "worker"),
		{"kind": "Secret", "metadata": map[string]any{"name": "db"},
			"data": map[string]any{"uri": base64.StdEncoding.EncodeToString([]byte("postgres://app:s3cr3t@postgres:5432/app"))}},
	}
}

func TestDependencies(t *testing.T) {
	got := Dependencies(world(), "shop", "web", 2, 3)
	var names []string
	for _, d := range got {
		names = append(names, fmt.Sprintf("%s@%d", d.Workload, d.Depth))
	}
	if strings.Join(names, " ") != "api@1 postgres@1 cache@2" {
		t.Fatalf("deps %v", got)
	}
	if got[1].Via != "env DATABASE_URL (Secret db key uri) → Service postgres" || got[2].Via != "via api: env CACHE → Service cache" {
		t.Errorf("via %q / %q", got[1].Via, got[2].Via)
	}
	for _, d := range got {
		if strings.Contains(d.Via, "s3cr3t") || strings.Contains(d.Via, "postgres://") {
			t.Fatalf("a value leaked: %q", d.Via)
		}
	}
	// bounds: one hop, at most one workload
	if got := Dependencies(world(), "shop", "web", 1, 1); len(got) != 1 || got[0].Workload != "api" {
		t.Errorf("bounded %v", got)
	}
	// negatives: a bare word under a key that is no address (MODE=api) is not a host; another namespace's host is not
	// this namespace's Service; a workload without references has no dependencies
	objs := []map[string]any{dep("web", env("MODE", "api"), env("PEER", "api.other-ns.svc:8080"), env("EXT", "https://api.example.com")),
		dep("api"), svc("api", "api")}
	if got := Dependencies(objs, "shop", "web", 2, 3); len(got) != 0 {
		t.Errorf("false dependencies %v", got)
	}
	if got := Dependencies(world(), "shop", "worker", 2, 3); len(got) != 0 {
		t.Errorf("worker %v", got)
	}
	// a host key makes a bare word a host; the namespace-qualified name too
	objs = []map[string]any{dep("web", env("PGHOST", "postgres"), env("API", "api.shop.svc.cluster.local")), dep("postgres"), dep("api"),
		svc("postgres", "postgres"), svc("api", "api")}
	if got := Dependencies(objs, "shop", "web", 1, 3); len(got) != 2 {
		t.Errorf("host keys %v", got)
	}
}

// fakeProm: per workload (the pod regex in the query), a restart at podAt and ReplicaSets created at rsAt.
type fakeProm struct {
	podAt, rsAt map[string]time.Time
}

func (f *fakeProm) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	m := regexp.MustCompile(`pod=~"([a-z]+)-|replicaset=~"([a-z]+)-`).FindStringSubmatch(expr)
	if m == nil {
		return nil, nil
	}
	name := m[1] + m[2]
	switch {
	case strings.HasPrefix(expr, "max by (replicaset)"):
		if t, ok := f.rsAt[name]; ok {
			return []prometheus.Sample{{Labels: map[string]string{"replicaset": name + "-abc"}, Value: float64(t.Unix())}}, nil
		}
		return nil, nil
	case strings.HasPrefix(expr, "min by"):
		at, ok := f.podAt[name]
		if !ok {
			at = start.Add(-48 * time.Hour)
		}
		return []prometheus.Sample{{Labels: map[string]string{"container": name, "image": name + ":1"}, Value: float64(at.Unix())}}, nil
	}
	return []prometheus.Sample{{Labels: map[string]string{"container": name, "image": name + ":1"}, Value: 1}}, nil
}

type dirForge struct{}

func (dirForge) Checkout(context.Context, string) (string, error) {
	return os.MkdirTemp("", "upstream-test-")
}

func provider(prom *fakeProm, commits map[string]map[string]string) *Provider {
	return &Provider{Forge: dirForge{}, Changes: recentchange.New(prom, 0),
		Render: func(string, string, string) ([]map[string]any, error) { return world(), nil },
		RepoFacts: func(_, _, name string, _ time.Time) map[string]string {
			if c, ok := commits[name]; ok {
				return c
			}
			return map[string]string{contract.LabelRepoCommit: "none"}
		}}
}

func sym() contract.Symptom {
	return contract.Symptom{Kind: "availability-burn", StartsAt: start, Annotations: map[string]string{contract.AnnotationRecentChange: "Recent change of shop/web …\n"},
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web", Repo: "/repo",
			Labels: map[string]string{contract.LabelChange: "none", contract.LabelChangeGitops: "0"}}}
}

func commit(lead time.Duration, paths string) map[string]string {
	return map[string]string{contract.LabelRepoCommit: "abcdef123456", contract.LabelRepoCommitLead: fmt.Sprint(int(lead.Seconds())),
		contract.LabelRepoCommitSubject: "pin postgres", contract.LabelRepoCommitFiles: "base/postgres.yaml", contract.LabelRepoCommitPaths: paths}
}

func TestEnrichUpstreamCommit(t *testing.T) {
	// postgres: committed 10m before the symptom, its rollout 9m before
	prom := &fakeProm{podAt: map[string]time.Time{"postgres": start.Add(-9 * time.Minute)}, rsAt: map[string]time.Time{"postgres": start.Add(-9 * time.Minute)}}
	s := sym()
	if err := provider(prom, map[string]map[string]string{"postgres": commit(10*time.Minute, "nodeSelector")}).Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	l := s.Target.Labels
	if l[LabelChecked] != "api+postgres+cache" || l[LabelChange] != "postgres" || l[LabelPaths] != "nodeSelector" {
		t.Fatalf("labels %v", l)
	}
	txt := s.Annotations[contract.AnnotationRecentChange]
	for _, want := range []string{"Recent change of shop/web …\nWorkloads the target depends on",
		"Upstream postgres — the target depends on it (env DATABASE_URL (Secret db key uri) → Service postgres)",
		"  Recent change of shop/postgres", `commit abcdef123456 "pin postgres"`, "Fields it changed: nodeSelector"} {
		if !strings.Contains(txt, want) {
			t.Errorf("text lacks %q:\n%s", want, txt)
		}
	}
	if strings.Contains(txt, "s3cr3t") {
		t.Fatal("a secret value in the text")
	}
	// decide reads it: the model's gitops_change of a scheduling fault is not cut
	f := axisrules.FactsOfTarget("web", l)
	if !f.Upstream || !reflect.DeepEqual(f.UpstreamPaths, []string{"nodeSelector"}) {
		t.Fatalf("decide facts %+v", f)
	}
	if r := axisrules.ResolveFull("unknown", "scheduling", "gitops_change", f); r.Origin != decide.GitopsChange {
		t.Errorf("resolved %+v", r)
	}
}

func TestEnrichNoUpstreamCommit(t *testing.T) {
	// a commit to postgres, but no rollout followed it; api has no commit at all
	prom := &fakeProm{}
	s := sym()
	if err := provider(prom, map[string]map[string]string{"postgres": commit(10*time.Minute, "nodeSelector")}).Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if l := s.Target.Labels; l[LabelChange] != "none" || l[LabelPaths] != "" {
		t.Fatalf("labels %v", l)
	}
	f := axisrules.FactsOfTarget("web", s.Target.Labels)
	if f.Upstream {
		t.Fatal("upstream fact without a rollout")
	}
	if r := axisrules.ResolveFull("unknown", "scheduling", "gitops_change", f); r.Origin != decide.UnknownO {
		t.Errorf("resolved %+v", r)
	}
}

func TestEnrichLeavesOthersAlone(t *testing.T) {
	p := provider(&fakeProm{}, nil)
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
	// a target that references nothing: labels "none", the text untouched
	p.Render = func(string, string, string) ([]map[string]any, error) { return []map[string]any{dep("web")}, nil }
	s := sym()
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Target.Labels[LabelChecked] != "none" || s.Annotations[contract.AnnotationRecentChange] != "Recent change of shop/web …\n" {
		t.Fatalf("%v %q", s.Target.Labels, s.Annotations[contract.AnnotationRecentChange])
	}
}

func TestHostNames(t *testing.T) {
	for _, c := range []struct{ v, key, want string }{
		{"postgres://u:pw@db:5432/x?sslmode=disable", "", "db"},
		{"db:5432", "", "db"},
		{"app@db", "", ""},
		{"app@db", "PGHOST", "db"},
		{"db", "DB_HOST", "db"},
		{"db", "MODE", ""},
		{"--upstream=api.ns.svc:80 --verbose", "", "api.ns.svc"},
		{"redis://cache,http://api:8080/x", "", "cache api"},
	} {
		if got := strings.Join(hostNames(c.v, c.key), " "); got != c.want {
			t.Errorf("hostNames(%q, %q) = %q, want %q", c.v, c.key, got, c.want)
		}
	}
}

// recent_change.baseline_markers: the upstream finding is cut at the target's baseline like the target's own. The
// previous run's commit to an upstream (before the reset's marker) is not a recent change; one after it still is;
// without a marker nothing changes.
func TestEnrichUpstreamBaselineCut(t *testing.T) {
	// postgres: the previous run's commit 4m27s before the symptom, its rollout 4m20s before; the marker 42s before
	prom := &fakeProm{podAt: map[string]time.Time{"postgres": start.Add(-260 * time.Second)}, rsAt: map[string]time.Time{"postgres": start.Add(-260 * time.Second)}}
	commits := map[string]map[string]string{"postgres": commit(267*time.Second, "nodeSelector")}
	s := sym()
	s.Target.Labels[workloadspec.LabelRepoBaselineLead] = "42"
	if err := provider(prom, commits).Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	l := s.Target.Labels
	if l[LabelChecked] != "api+postgres+cache" || l[LabelChange] != "none" || l[LabelPaths] != "" {
		t.Fatalf("labels %v", l)
	}
	txt := s.Annotations[contract.AnnotationRecentChange]
	for _, want := range []string{"  Recent change of shop/postgres", "lookback 42s", "baseline: the repository marks a reset to a known baseline 42s",
		"repository: no commit in the gitops repository changed this workload"} {
		if !strings.Contains(txt, want) {
			t.Errorf("text lacks %q:\n%s", want, txt)
		}
	}
	if strings.Contains(txt, "abcdef123456") {
		t.Errorf("the pre-baseline commit is in the text:\n%s", txt)
	}
	f := axisrules.FactsOfTarget("web", l)
	if f.Upstream {
		t.Fatal("upstream fact from a commit before the baseline")
	}
	if r := axisrules.ResolveFull("unknown", "scheduling", "gitops_change", f); r.Origin != decide.UnknownO {
		t.Errorf("resolved %+v", r)
	}

	// no marker: as before, the commit and its rollout are the upstream change
	s = sym()
	if err := provider(prom, map[string]map[string]string{"postgres": commit(267*time.Second, "nodeSelector")}).Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if l := s.Target.Labels; l[LabelChange] != "postgres" || l[LabelPaths] != "nodeSelector" {
		t.Fatalf("no marker: labels %v", l)
	}
	if txt := s.Annotations[contract.AnnotationRecentChange]; strings.Contains(txt, "baseline:") || !strings.Contains(txt, "lookback 2h0m0s") {
		t.Errorf("no marker: text\n%s", txt)
	}

	// a commit after the marker (30s before the symptom, rollout 20s before) is still the upstream change
	prom = &fakeProm{podAt: map[string]time.Time{"postgres": start.Add(-20 * time.Second)}, rsAt: map[string]time.Time{"postgres": start.Add(-20 * time.Second)}}
	s = sym()
	s.Target.Labels[workloadspec.LabelRepoBaselineLead] = "42"
	if err := provider(prom, map[string]map[string]string{"postgres": commit(30*time.Second, "nodeSelector")}).Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if l := s.Target.Labels; l[LabelChange] != "postgres" {
		t.Fatalf("after the marker: labels %v", l)
	}
}

// WorkloadChange (the dependency localization's suspect) applies the same cut.
func TestWorkloadChangeBaselineCut(t *testing.T) {
	prom := &fakeProm{podAt: map[string]time.Time{"postgres": start.Add(-260 * time.Second)}, rsAt: map[string]time.Time{"postgres": start.Add(-260 * time.Second)}}
	facts := func(_, _, _ string, _ time.Time) map[string]string { return commit(267*time.Second, "nodeSelector") }
	ch := recentchange.New(prom, 0)
	fact, labels, text, err := WorkloadChange(context.Background(), ch, facts, "", "shop", "postgres", start,
		map[string]string{workloadspec.LabelRepoBaselineLead: "42"})
	if err != nil || fact != "0" || labels[contract.LabelRepoCommit] != "none" || !strings.Contains(text, "baseline:") {
		t.Fatalf("cut: %q %v %v\n%s", fact, labels, err, text)
	}
	fact, labels, _, err = WorkloadChange(context.Background(), ch, facts, "", "shop", "postgres", start, nil)
	if err != nil || fact != "1" || labels[contract.LabelRepoCommit] != "abcdef123456" {
		t.Fatalf("no marker: %q %v %v", fact, labels, err)
	}
}
