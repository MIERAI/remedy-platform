package recentchange

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

var start = time.Date(2026, 12, 1, 9, 4, 0, 0, time.UTC)

// fakeProm answers the two queries of one target (by their shape) and records what it was asked.
type fakeProm struct {
	current, window []prometheus.Sample
	minutes, last   []prometheus.Sample // health queries (several earlier images)
	replicasets     []prometheus.Sample // ReplicaSet creation times of the target (RolloutQuery)
	err             error
	asked           []string
	at              []time.Time
}

func (f *fakeProm) Vector(_ context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	f.asked, f.at = append(f.asked, expr), append(f.at, at)
	if f.err != nil {
		return nil, f.err
	}
	if strings.HasPrefix(expr, "max by (replicaset)") {
		return f.replicasets, nil
	}
	if strings.HasPrefix(expr, "min by") {
		return f.current, nil
	}
	if strings.HasPrefix(expr, "count_over_time(") {
		if f.minutes == nil { // default: every image of the window ran healthy for an hour
			var out []prometheus.Sample
			for _, w := range f.window {
				out = append(out, prometheus.Sample{Labels: map[string]string{"image": w.Labels["image"]}, Value: 60})
			}
			for _, c := range f.current {
				out = append(out, prometheus.Sample{Labels: map[string]string{"image": c.Labels["image"]}, Value: 60})
			}
			return out, nil
		}
		return f.minutes, nil
	}
	if strings.HasPrefix(expr, "max_over_time(timestamp(") {
		if f.last == nil {
			var out []prometheus.Sample
			for _, w := range append(append([]prometheus.Sample{}, f.window...), f.current...) {
				out = append(out, prometheus.Sample{Labels: map[string]string{"image": w.Labels["image"]}, Value: float64(start.Add(-10 * time.Minute).Unix())})
			}
			return out, nil
		}
		return f.last, nil
	}
	return f.window, nil
}

func smp(container, image string, v float64) prometheus.Sample {
	return prometheus.Sample{Labels: map[string]string{"container": container, "image": image}, Value: v}
}

func sym() contract.Symptom {
	return contract.Symptom{Kind: "availability-burn", StartsAt: start,
		Target: contract.Target{Kind: "k8s-workload", Namespace: "storefront-prod", Name: "api", Labels: map[string]string{"keep": "1"}}}
}

func TestImageChange(t *testing.T) {
	newStart := float64(start.Add(-4 * time.Minute).Unix())
	f := &fakeProm{
		current: []prometheus.Sample{smp("api", "ghcr.io/x/api:8583a3a", newStart), smp("proxy", "envoy:1.30", float64(start.Add(-48*time.Hour).Unix()))},
		window:  []prometheus.Sample{smp("api", "ghcr.io/x/api:1111111", 1), smp("api", "ghcr.io/x/api:8583a3a", 1), smp("proxy", "envoy:1.30", 1)},
	}
	s := sym()
	if err := New(f, 0).Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	l := s.Target.Labels
	want := map[string]string{
		contract.LabelChange: "image", contract.LabelChangeImage: "1", contract.LabelChangeLead: "240", contract.LabelChangeContainer: "api",
		contract.LabelChangeImageFrom: "ghcr.io/x/api:1111111", contract.LabelChangeImageTo: "ghcr.io/x/api:8583a3a",
		contract.LabelChangeTagFrom: "1111111", contract.LabelChangeTagTo: "8583a3a", "keep": "1",
	}
	for k, v := range want {
		if l[k] != v {
			t.Errorf("%s = %q, want %q", k, l[k], v)
		}
	}
	txt := s.Annotations[contract.AnnotationRecentChange]
	if !strings.Contains(txt, "ghcr.io/x/api:1111111 -> ghcr.io/x/api:8583a3a") || !strings.Contains(txt, "4m0s before") {
		t.Fatal(txt)
	}
	// queries: evaluated at the symptom start (the ReplicaSet query also DefaultSettle after it, rolloutSamples); the
	// pod selector keeps api-worker out
	if len(f.asked) != 6 || !f.at[4].Equal(start) || !f.at[5].Equal(start.Add(DefaultSettle)) || !f.at[0].Equal(start) || !strings.Contains(f.asked[0], `pod=~"api-([a-z0-9]+-[a-z0-9]+|[0-9]+)"`) ||
		!strings.Contains(f.asked[1], "[2h]") {
		t.Fatalf("%v %v", f.asked, f.at)
	}
}

func TestMidRolloutAndAmbiguous(t *testing.T) {
	// both versions still running (rollout in progress): the newer one is "to"
	f := &fakeProm{current: []prometheus.Sample{
		smp("api", "r/api:old", float64(start.Add(-30*time.Hour).Unix())),
		smp("api", "r/api:new", float64(start.Add(-2*time.Minute).Unix())),
	}}
	c, err := New(f, 0).Find(context.Background(), "ns", "api", start)
	if err != nil || c.Kind != "image" || c.From != "r/api:old" || c.To != "r/api:new" || c.Lead != 2*time.Minute {
		t.Fatalf("%+v %v", c, err)
	}
	// two earlier images in the window, neither ran healthy long enough: previous unknown
	f = &fakeProm{
		current: []prometheus.Sample{smp("api", "r/api:c", float64(start.Add(-time.Minute).Unix()))},
		window:  []prometheus.Sample{smp("api", "r/api:a", 1), smp("api", "r/api:b", 1), smp("api", "r/api:c", 1)},
		minutes: []prometheus.Sample{},
	}
	c, _ = New(f, 0).Find(context.Background(), "ns", "api", start)
	if c.Kind != "image" || c.From != "" || len(c.Others) != 2 {
		t.Fatalf("%+v", c)
	}
	s := sym()
	New(f, 0).Enrich(context.Background(), &s)
	if s.Target.Labels[contract.LabelChangeTagFrom] != "" || !strings.Contains(s.Annotations[contract.AnnotationRecentChange], "no healthy previous version") {
		t.Fatalf("%v", s.Target.Labels)
	}
}

func TestRestartAndNone(t *testing.T) {
	f := &fakeProm{
		current: []prometheus.Sample{smp("api", "r/api:same", float64(start.Add(-5*time.Minute).Unix()))},
		window:  []prometheus.Sample{smp("api", "r/api:same", 1)},
	}
	s := sym()
	New(f, 0).Enrich(context.Background(), &s)
	if s.Target.Labels[contract.LabelChange] != "restart" || s.Target.Labels[contract.LabelChangeImage] != "0" || s.Target.Labels[contract.LabelChangeLead] != "300" {
		t.Fatalf("%v", s.Target.Labels)
	}
	f.current = []prometheus.Sample{smp("api", "r/api:same", float64(start.Add(-72*time.Hour).Unix()))}
	s = sym()
	New(f, 0).Enrich(context.Background(), &s)
	if s.Target.Labels[contract.LabelChange] != "none" || s.Target.Labels[contract.LabelChangeLead] != "" {
		t.Fatalf("%v", s.Target.Labels)
	}
	if !strings.Contains(s.Annotations[contract.AnnotationRecentChange], "no new pods") {
		t.Fatal(s.Annotations)
	}
}

func TestSkipAndErrors(t *testing.T) {
	f := &fakeProm{}
	for _, s := range []contract.Symptom{
		{StartsAt: start, Target: contract.Target{Name: "api"}},
		{StartsAt: start, Target: contract.Target{Namespace: "ns", Name: `api"} or vector(1) #`}},
		{Target: contract.Target{Namespace: "ns", Name: "api"}},
	} {
		if err := New(f, 0).Enrich(context.Background(), &s); err != nil || s.Target.Labels != nil {
			t.Fatalf("%+v %v", s, err)
		}
	}
	if len(f.asked) != 0 {
		t.Fatalf("queried for unusable targets: %v", f.asked)
	}
	s := sym()
	if err := New(&fakeProm{err: errors.New("down")}, 0).Enrich(context.Background(), &s); err == nil || s.Target.Labels[contract.LabelChange] != "" {
		t.Fatalf("%v %v", err, s.Target.Labels)
	}
}

func TestTag(t *testing.T) {
	for in, want := range map[string]string{"r/a:1": "1", "localhost:5000/a": "", "localhost:5000/a:v2": "v2", "a@sha256:ab": "sha256:ab", "a": ""} {
		if got := Tag(in); got != want {
			t.Errorf("Tag(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestAmbiguousPicksLastHealthy: a → b → c in the window, b ran ready only 3 minutes (a broken release that was
// rolled forward), a ran ready for an hour: the previous version is a, the last revision that was healthy for a
// sustained period — not "unknown".
func TestAmbiguousPicksLastHealthy(t *testing.T) {
	img := func(i string, v float64) prometheus.Sample {
		return prometheus.Sample{Labels: map[string]string{"image": i}, Value: v}
	}
	f := &fakeProm{
		current: []prometheus.Sample{smp("api", "r/api:c", float64(start.Add(-time.Minute).Unix()))},
		window:  []prometheus.Sample{smp("api", "r/api:a", 1), smp("api", "r/api:b", 1), smp("api", "r/api:c", 1)},
		minutes: []prometheus.Sample{img("r/api:a", 60), img("r/api:b", 3), img("r/api:c", 1)},
		last: []prometheus.Sample{img("r/api:a", float64(start.Add(-20*time.Minute).Unix())), img("r/api:b", float64(start.Add(-5*time.Minute).Unix())),
			img("r/api:c", float64(start.Unix()))},
	}
	c, err := New(f, 0).Find(context.Background(), "ns", "api", start)
	if err != nil || c.From != "r/api:a" || c.To != "r/api:c" || !strings.Contains(c.Note, "持续健康") {
		t.Fatalf("%+v %v", c, err)
	}
	if !strings.Contains(f.asked[2], `container="api"`) || !strings.Contains(f.asked[2], "[2h:1m]") {
		t.Fatalf("health query %s", f.asked[2])
	}
	s := sym()
	if err := New(f, 0).Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Target.Labels[contract.LabelChangeTagFrom] != "a" || !strings.Contains(s.Annotations[contract.AnnotationRecentChange], "持续健康") {
		t.Fatalf("%v\n%s", s.Target.Labels, s.Annotations[contract.AnnotationRecentChange])
	}
	// none healthy long enough: still unknown
	f.minutes = []prometheus.Sample{img("r/api:a", 4), img("r/api:b", 3)}
	if c, _ = New(f, 0).Find(context.Background(), "ns", "api", start); c.From != "" {
		t.Fatalf("%+v", c)
	}
}

// TestSameImageTwoSpellings: docker.io/x:1 and x:1 are one image — a restart, not an image change.
func TestSameImageTwoSpellings(t *testing.T) {
	f := &fakeProm{
		current: []prometheus.Sample{smp("web", "docker.io/remedy-zoo/web:1", float64(start.Add(-6*time.Minute).Unix()))},
		window:  []prometheus.Sample{smp("web", "remedy-zoo/web:1", 1), smp("web", "docker.io/remedy-zoo/web:1", 1)},
	}
	c, err := New(f, 0).Find(context.Background(), "ns", "web", start)
	if err != nil || c.Kind != "restart" || c.To != "remedy-zoo/web:1" {
		t.Fatalf("%+v %v", c, err)
	}
	if Normalize("docker.io/library/postgres:16") != "postgres:16" || Normalize("ghcr.io/x/y:1") != "ghcr.io/x/y:1" {
		t.Fatal("normalize")
	}
}

// TestPreviousNeverHealthy: the only earlier image never ran ready (a bad tag that was reset): not a rollback target.
func TestPreviousNeverHealthy(t *testing.T) {
	f := &fakeProm{
		current: []prometheus.Sample{smp("api", "r/api:good", float64(start.Add(-3*time.Minute).Unix()))},
		window:  []prometheus.Sample{smp("api", "r/api:does-not-exist", 1), smp("api", "r/api:good", 1)},
		minutes: []prometheus.Sample{{Labels: map[string]string{"image": "r/api:does-not-exist"}, Value: 0}},
	}
	c, err := New(f, 0).Find(context.Background(), "ns", "api", start)
	if err != nil || c.From != "" || !strings.Contains(c.Note, "回滚目标") {
		t.Fatalf("%+v %v", c, err)
	}
}

// GitopsFact: a repository commit counts only when it changed the target, lies within the lookback before the
// symptom and a rollout followed it; otherwise "0"; no repository labels → no fact.
func TestGitopsFact(t *testing.T) {
	lb := 2 * time.Hour
	repo := func(commit, lead string) map[string]string {
		return map[string]string{contract.LabelRepoCommit: commit, contract.LabelRepoCommitLead: lead,
			contract.LabelRepoCommitSubject: "worker: fail fast", contract.LabelRepoCommitFiles: "storefront/base/worker.yaml"}
	}
	restart := Change{Kind: "restart", Lead: 3 * time.Minute}
	for _, c := range []struct {
		name   string
		labels map[string]string
		ch     Change
		want   string
	}{
		{"commit then rollout", repo("abcdef123456", "240"), restart, "1"},
		{"image change after the commit", repo("abcdef123456", "240"), Change{Kind: "image", Lead: time.Minute}, "1"},
		{"rollout a few seconds before the commit time (clock skew)", repo("abcdef123456", "170"), restart, "1"},
		{"no rollout", repo("abcdef123456", "240"), Change{Kind: "none"}, "0"},
		{"rollout long before the commit", repo("abcdef123456", "60"), restart, "0"},
		{"rollout after the symptom", repo("abcdef123456", "240"), Change{Kind: "restart", Lead: -time.Minute}, "0"},
		{"commit outside the lookback", repo("abcdef123456", "9000"), Change{Kind: "restart", Lead: 8000 * time.Second}, "0"},
		{"history shows no change", repo("none", ""), restart, "0"},
		{"repository not looked at", map[string]string{}, restart, ""},
	} {
		got, line := GitopsFact(c.labels, c.ch, lb, DefaultSyncWindow)
		if got != c.want || (got != "") != (line != "") {
			t.Errorf("%s: %q %q, want %q", c.name, got, line, c.want)
		}
		if got == "1" && !strings.Contains(line, "abcdef123456") {
			t.Errorf("%s: line %q", c.name, line)
		}
	}
}

func rsAt(name string, lead time.Duration) prometheus.Sample {
	return prometheus.Sample{Labels: map[string]string{"replicaset": name}, Value: float64(start.Add(-lead).Unix())}
}

// With ReplicaSet series the rollout is the pod template's change, not a pod's start time: the first ReplicaSet
// within the sync window after the commit, and no later one.
func TestGitopsFactReplicaSets(t *testing.T) {
	lb := 2 * time.Hour
	repo := func(lead string) map[string]string {
		return map[string]string{contract.LabelRepoCommit: "abcdef123456", contract.LabelRepoCommitLead: lead,
			contract.LabelRepoCommitSubject: "api: add a startup probe", contract.LabelRepoCommitFiles: "storefront/base/api.yaml",
			contract.LabelRepoCommitPaths: "containers[api].startupProbe"}
	}
	rs := func(leads ...time.Duration) Change {
		// the pods' start time is deliberately unhelpful (an old pod of the same image: before the commit)
		return Change{Kind: "restart", Lead: 90 * time.Second, RolloutsSeen: true, RolloutLeads: leads}
	}
	sec := time.Second
	for _, c := range []struct {
		name   string
		labels map[string]string
		ch     Change
		want   string
		text   string
	}{
		{"ReplicaSet right after the commit, pods older than the commit", repo("24"), rs(20 * sec), "1", "gitops_change"},
		{"ReplicaSet seconds before the commit time (clock skew)", repo("24"), rs(50 * sec), "1", "gitops_change"},
		{"ReplicaSet within the sync window", repo("400"), rs(150 * sec), "1", "gitops_change"},
		{"ReplicaSet created long before the commit", repo("24"), rs(900 * sec), "0", "No rollout"},
		{"no ReplicaSet in the lookback", repo("24"), rs(), "0", "No rollout"},
		{"first rollout after the sync window", repo("800"), rs(100 * sec), "0", "outside the sync window"},
		{"template changed again after the commit's rollout", repo("400"), rs(80*sec, 390*sec), "0", "changed 2 times"},
		{"the older ReplicaSet of an earlier change does not count", repo("100"), rs(60*sec, 3000*sec), "1", "gitops_change"},
		// the previous sync's ReplicaSet lies within the clock-skew allowance before the commit (api-image-pull-always,
		// web-pod-affinity-missing-peer): it is an earlier change, not a second one after the commit
		{"ReplicaSet of the previous sync seconds before the commit", repo("10"), rs(5*sec, 60*sec), "1", "gitops_change"},
		{"ReplicaSet of the previous sync, the commit's own ReplicaSet later", repo("30"), rs(20*sec, 42*sec), "1", "gitops_change"},
		{"two ReplicaSets after the commit still count as changed again", repo("400"), rs(80*sec, 390*sec, 430*sec), "0", "changed 2 times"},
		{"two ReplicaSets only in the skew window: ambiguous, not taken", repo("24"), rs(50*sec, 70*sec), "0", "changed 2 times"},
	} {
		got, line := GitopsFact(c.labels, c.ch, lb, DefaultSyncWindow)
		if got != c.want || !strings.Contains(line, c.text) {
			t.Errorf("%s: %q %q, want %q / %q", c.name, got, line, c.want, c.text)
		}
		if !strings.Contains(line, "Fields it changed: containers[api].startupProbe") {
			t.Errorf("%s: no field paths in %q", c.name, line)
		}
	}
	// a shorter configured window
	if got, _ := GitopsFact(repo("400"), rs(150*sec), lb, time.Minute); got != "0" {
		t.Errorf("sync window 1m: %q", got)
	}
}

// Find reads the ReplicaSets of the target through RolloutQuery; Enrich turns them into the fact.
func TestEnrichUsesReplicaSets(t *testing.T) {
	podStart := float64(start.Add(-90 * time.Second).Unix())
	f := &fakeProm{
		current:     []prometheus.Sample{smp("api", "ghcr.io/x/api:1", podStart)},
		window:      []prometheus.Sample{smp("api", "ghcr.io/x/api:1", 1)},
		replicasets: []prometheus.Sample{rsAt("api-69f8f595f6", 20*time.Second), rsAt("api-6684484779", 5*time.Hour)},
	}
	s := sym()
	s.Target.Labels = map[string]string{contract.LabelRepoCommit: "abcdef123456", contract.LabelRepoCommitLead: "24",
		contract.LabelRepoCommitSubject: "api: add a startup probe", contract.LabelRepoCommitFiles: "storefront/base/api.yaml"}
	if err := New(f, 0).Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Target.Labels[contract.LabelChangeGitops] != "1" {
		t.Fatalf("gitops fact %q\n%s", s.Target.Labels[contract.LabelChangeGitops], s.Annotations[contract.AnnotationRecentChange])
	}
	var asked bool
	for _, q := range f.asked {
		if q == RolloutQuery("storefront-prod", "api") {
			asked = true
		}
	}
	if !asked {
		t.Errorf("queries %v", f.asked)
	}
	if !strings.Contains(RolloutQuery("storefront-prod", "api"), `owner_name="api"`) {
		t.Error(RolloutQuery("storefront-prod", "api"))
	}
}
