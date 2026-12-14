package recentchange

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/context/workloadspec"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// refProm answers the referenced-object queries: per object name its creation time and write count (missing = no
// series), and the target's rollout queries through fakeProm.
type refProm struct {
	fakeProm
	created map[string]float64
	writes  map[string]float64
	asked   []string
}

func (f *refProm) Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	if !strings.Contains(expr, "kube_configmap") && !strings.Contains(expr, "kube_secret") {
		return f.fakeProm.Vector(ctx, expr, at)
	}
	f.asked = append(f.asked, expr)
	m := f.writes
	if strings.HasPrefix(expr, "max(") {
		m = f.created
	}
	for name, v := range m {
		if strings.Contains(expr, `="`+name+`"`) {
			return []prometheus.Sample{{Value: v}}, nil
		}
	}
	return nil, nil
}

// the constants mirrored across packages agree
func TestConfigRefsLabelsAgree(t *testing.T) {
	if labelConfigRefs != workloadspec.LabelConfigRefs || repoSuffix != workloadspec.RepoSuffix {
		t.Fatalf("%q/%q vs workloadspec %q/%q", labelConfigRefs, repoSuffix, workloadspec.LabelConfigRefs, workloadspec.RepoSuffix)
	}
	f := axisrules.FactsOf(map[string]string{contract.LabelChangeGitops: "1", LabelConfigRefsChanged: "1"})
	if f.ConfigRefs != axisrules.ConfigRefsChanged {
		t.Fatalf("decide reads %v from %s", f.ConfigRefs, LabelConfigRefsChanged)
	}
}

func refLabels(refs string) map[string]string {
	l := map[string]string{contract.LabelRepoCommit: "abcdef123456", contract.LabelRepoCommitLead: "600",
		contract.LabelRepoCommitSubject: "worker: read the timeout from config", contract.LabelRepoCommitFiles: "storefront/base/worker.yaml"}
	if refs != "" {
		l[labelConfigRefs] = refs
	}
	return l
}

func TestConfigRefsFact(t *testing.T) {
	commit := float64(start.Add(-600 * time.Second).Unix())
	for _, c := range []struct {
		name    string
		refs    string
		created map[string]float64
		writes  map[string]float64
		want    string
		text    string
	}{
		{"references not known", "", nil, nil, "?", "not known"},
		{"no references", "none", nil, nil, "0", "none"},
		{"ConfigMap written after the commit", "ConfigMap/worker-settings", map[string]float64{"worker-settings": commit - 3600}, map[string]float64{"worker-settings": 1}, "1", "written 1 time(s)"},
		{"Secret created after the commit", "ConfigMap/worker-settings+Secret/worker-overrides",
			map[string]float64{"worker-settings": commit - 3600, "worker-overrides": commit + 60}, map[string]float64{"worker-settings": 0, "worker-overrides": 0}, "1", "Secret/worker-overrides (created"},
		{"nothing written since the commit", "ConfigMap/worker-settings+Secret/worker-overrides",
			map[string]float64{"worker-settings": commit - 3600, "worker-overrides": commit - 3600}, map[string]float64{"worker-settings": 0, "worker-overrides": 0}, "0", "no write seen"},
		{"a reference without series", "ConfigMap/worker-settings+Secret/worker-overrides",
			map[string]float64{"worker-settings": commit - 3600}, map[string]float64{"worker-settings": 0}, "?", "not known (no series): Secret/worker-overrides"},
		// a ConfigMap the repository declares is written by its applier right after the commit: only writes later than
		// the sync window count (here: the fake counts every write in the window it is asked about)
		{"declared ConfigMap: its window starts a sync window after the commit", "ConfigMap/worker-settings:repo",
			map[string]float64{"worker-settings": commit + 30}, map[string]float64{"worker-settings": 0}, "0", "no write seen: ConfigMap/worker-settings"},
	} {
		p := &Provider{Src: &refProm{created: c.created, writes: c.writes}}
		got, line := p.configRefsFact(context.Background(), "zoo", refLabels(c.refs), start)
		if got != c.want || !strings.Contains(line, c.text) {
			t.Errorf("%s: %q %q, want %q / %q", c.name, got, line, c.want, c.text)
		}
	}
}

// the window of a declared reference starts a sync window after the commit; of another, at the commit
func TestConfigRefsQueriesWindow(t *testing.T) {
	src := &refProm{created: map[string]float64{"a": 1, "b": 1}, writes: map[string]float64{"a": 0, "b": 0}}
	p := &Provider{Src: src, SyncWindow: 2 * time.Minute}
	p.configRefsFact(context.Background(), "zoo", refLabels("ConfigMap/a:repo+Secret/b"), start)
	joined := strings.Join(src.asked, "\n")
	for _, want := range []string{`kube_configmap_metadata_resource_version{namespace="zoo",configmap="a"}[480s]`,
		`kube_secret_metadata_resource_version{namespace="zoo",secret="b"}[600s]`, `max(kube_secret_created{namespace="zoo",secret="b"})`} {
		if !strings.Contains(joined, want) {
			t.Errorf("no %s in\n%s", want, joined)
		}
	}
	if _, _, ok := ConfigRefsQueries("zoo", "PersistentVolumeClaim", "x", time.Minute); ok {
		t.Error("only ConfigMaps and Secrets are queried")
	}
}

// Enrich: the switch off asks nothing more and writes no label (the labels and the text as before); on, a repository
// finding "1" gets the check; a finding "0" does not.
func TestEnrichConfigRefsSwitch(t *testing.T) {
	commit := float64(start.Add(-600 * time.Second).Unix())
	mk := func() *refProm {
		return &refProm{fakeProm: fakeProm{
			current:     []prometheus.Sample{{Labels: map[string]string{"container": "worker", "image": "w:1"}, Value: float64(start.Add(-8 * time.Minute).Unix())}},
			window:      []prometheus.Sample{{Labels: map[string]string{"container": "worker", "image": "w:1"}, Value: 1}},
			replicasets: []prometheus.Sample{rsAt("worker-abc", 9*time.Minute)},
		}, created: map[string]float64{"worker-settings": commit - 3600}, writes: map[string]float64{"worker-settings": 2}}
	}
	sym := func() *contract.Symptom {
		return &contract.Symptom{StartsAt: start, Target: contract.Target{Kind: "k8s-workload", Namespace: "zoo", Name: "worker",
			Labels: refLabels("ConfigMap/worker-settings")}}
	}
	off, on := mk(), mk()
	s0, s1 := sym(), sym()
	if err := New(off, 0).Enrich(context.Background(), s0); err != nil {
		t.Fatal(err)
	}
	pOn := New(on, 0)
	pOn.ConfigRefs = true
	if err := pOn.Enrich(context.Background(), s1); err != nil {
		t.Fatal(err)
	}
	if s0.Target.Labels[contract.LabelChangeGitops] != "1" || s1.Target.Labels[contract.LabelChangeGitops] != "1" {
		t.Fatalf("finding: %q %q", s0.Target.Labels[contract.LabelChangeGitops], s1.Target.Labels[contract.LabelChangeGitops])
	}
	if _, ok := s0.Target.Labels[LabelConfigRefsChanged]; ok || len(off.asked) != 0 {
		t.Errorf("off: label %v, asked %v", s0.Target.Labels, off.asked)
	}
	if strings.Contains(s0.Annotations[contract.AnnotationRecentChange], "referenced ConfigMaps") {
		t.Errorf("off: text %q", s0.Annotations[contract.AnnotationRecentChange])
	}
	if s1.Target.Labels[LabelConfigRefsChanged] != "1" || !strings.Contains(s1.Annotations[contract.AnnotationRecentChange], "ConfigMap/worker-settings (written 2") {
		t.Errorf("on: %q %q", s1.Target.Labels[LabelConfigRefsChanged], s1.Annotations[contract.AnnotationRecentChange])
	}
	// on, but the repository finding is "0": no check
	none := mk()
	s2 := sym()
	s2.Target.Labels[contract.LabelRepoCommit] = "none"
	pOn2 := New(none, 0)
	pOn2.ConfigRefs = true
	if err := pOn2.Enrich(context.Background(), s2); err != nil {
		t.Fatal(err)
	}
	if _, ok := s2.Target.Labels[LabelConfigRefsChanged]; ok || len(none.asked) != 0 {
		t.Errorf("finding 0: label written / asked %v", none.asked)
	}
}

// FactsOnly: the same finding, the text without the platform's conclusion; off: the text as before (the conclusion
// sentence is there).
func TestGitopsFactsOnly(t *testing.T) {
	lb := 2 * time.Hour
	sec := time.Second
	labels := map[string]string{contract.LabelRepoCommit: "abcdef123456", contract.LabelRepoCommitLead: "400",
		contract.LabelRepoCommitSubject: "s", contract.LabelRepoCommitFiles: "f"}
	for _, ch := range []Change{
		{Kind: "restart", Lead: 90 * sec, RolloutsSeen: true, RolloutLeads: []time.Duration{150 * sec}},           // 1
		{Kind: "restart", Lead: 90 * sec, RolloutsSeen: true, RolloutLeads: []time.Duration{80 * sec, 390 * sec}}, // changed twice
		{Kind: "restart", Lead: 90 * sec, RolloutsSeen: true},                                                     // no rollout
		{Kind: "restart", Lead: 90 * sec, RolloutsSeen: true, RolloutLeads: []time.Duration{10 * sec}},            // outside the sync window
	} {
		f0, _ := GitopsFact(labels, ch, lb, DefaultSyncWindow)
		f1, l1 := GitopsFactsOnly(labels, ch, lb, DefaultSyncWindow)
		if f0 != f1 {
			t.Errorf("%v: fact %q vs facts-only %q", ch.RolloutLeads, f0, f1)
		}
		for _, conclusion := range []string{"the platform takes", "the platform does not take", "not taken as"} {
			if strings.Contains(l1, conclusion) {
				t.Errorf("%v: facts-only line has %q: %q", ch.RolloutLeads, conclusion, l1)
			}
		}
		if !strings.Contains(l1, "abcdef123456") {
			t.Errorf("facts-only line lost the commit: %q", l1)
		}
	}
	if _, l := GitopsFact(labels, Change{Kind: "restart", Lead: 90 * sec, RolloutsSeen: true, RolloutLeads: []time.Duration{150 * sec}}, lb, DefaultSyncWindow); !strings.Contains(l, "the platform takes the origin as gitops_change") {
		t.Errorf("off: the text changed: %q", l)
	}
	far := map[string]string{contract.LabelRepoCommit: "abcdef123456", contract.LabelRepoCommitLead: "9000", contract.LabelRepoCommitSubject: "s", contract.LabelRepoCommitFiles: "f"}
	if f, l := GitopsFactsOnly(far, Change{Kind: "none"}, lb, DefaultSyncWindow); f != "0" || strings.Contains(l, "not taken") {
		t.Errorf("outside the lookback: %q %q", f, l)
	}
}
