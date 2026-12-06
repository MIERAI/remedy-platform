package kubestate

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func managed(manager string, at time.Duration) []any {
	return []any{map[string]any{"manager": manager, "operation": "Update", "time": ts(at)}}
}

// the healthy namespace plus live objects the repository does not declare
func withStrays() map[string][]map[string]any {
	objs := healthy()
	objs["items"] = append(objs["items"],
		map[string]any{"kind": "CronJob", "metadata": map[string]any{"name": "mem-hog", "creationTimestamp": ts(-30 * time.Minute),
			"managedFields": managed("kubectl-create", -30*time.Minute)},
			"spec": map[string]any{"schedule": "*/5 * * * *", "jobTemplate": map[string]any{"spec": map[string]any{"template": map[string]any{
				"spec": map[string]any{"containers": []any{map[string]any{"name": "h", "image": "busybox",
					"command": []any{"sh", "-c", "stress --vm-bytes 200M password=hunter2"}}}}}}}}},
		// owned by the CronJob: not a stray
		map[string]any{"kind": "Job", "metadata": map[string]any{"name": "mem-hog-123", "creationTimestamp": ts(-5 * time.Minute),
			"ownerReferences": []any{map[string]any{"kind": "CronJob", "name": "mem-hog"}}},
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "h", "image": "busybox"}}}}}},
		// written by the gitops applier but no longer declared: a pruning question, not a hand-made object
		map[string]any{"kind": "Deployment", "metadata": map[string]any{"name": "pruned", "creationTimestamp": ts(-72 * time.Hour),
			"managedFields": managed("argocd-controller", -72*time.Hour)},
			"spec": map[string]any{"replicas": 1, "template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "p", "image": "p:1"}}}}}},
		// old hand-made copy
		map[string]any{"kind": "Deployment", "metadata": map[string]any{"name": "web-copy", "creationTimestamp": ts(-24 * time.Hour),
			"managedFields": managed("kubectl-client-side-apply", -24*time.Hour)},
			"spec": map[string]any{"replicas": 1, "template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "w", "image": "web:old"}}}}}},
		map[string]any{"kind": "Service", "metadata": map[string]any{"name": "kubernetes", "creationTimestamp": ts(-999 * time.Hour)}, "spec": map[string]any{}},
	)
	return objs
}

func desiredOf(objs map[string][]map[string]any, extra ...map[string]any) func(context.Context, contract.Symptom) ([]map[string]any, error) {
	var d []map[string]any
	for _, o := range objs["items"] {
		switch o["kind"] {
		case "Deployment", "Service":
			if n := o["metadata"].(map[string]any)["name"]; n == "web" || n == "api" || n == "postgres" {
				d = append(d, map[string]any{"kind": o["kind"], "metadata": map[string]any{"name": n}})
			}
		}
	}
	d = append(d, extra...)
	return func(context.Context, contract.Symptom) ([]map[string]any, error) { return d, nil }
}

func strayEnrich(t *testing.T, objs map[string][]map[string]any, desired func(context.Context, contract.Symptom) ([]map[string]any, error)) contract.Symptom {
	t.Helper()
	p := &Provider{Get: &fake{objs: objs}, Desired: desired, Now: func() time.Time { return t0 }}
	s := contract.Symptom{Kind: "oom", StartsAt: t0.Add(-5 * time.Minute),
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web"}}
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStrayObjects(t *testing.T) {
	objs := withStrays()
	s := strayEnrich(t, objs, desiredOf(objs))
	l, txt := s.Target.Labels, s.Annotations[AnnotationState]
	if l[LabelStray] != "1" || l[LabelStrayObjects] != "CronJob/mem-hog" {
		t.Fatalf("labels %v", l)
	}
	// the drift labels are untouched: no resync target
	if l[LabelDrift] != "0" || l[LabelDriftName] != "" {
		t.Errorf("drift labels %v", l)
	}
	for _, want := range []string{"Stray: CronJob mem-hog exists in namespace shop but the gitops repository does not declare it",
		"created by kubectl-create", `schedule "*/5 * * * *" (active)`, "image busybox", "password=***",
		"Stray: Deployment web-copy", "older than the lookback"} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q in:\n%s", want, txt)
		}
	}
	for _, not := range []string{"mem-hog-123", "pruned", "Service kubernetes", "hunter2"} {
		if strings.Contains(txt, not) {
			t.Errorf("%q must not be listed:\n%s", not, txt)
		}
	}
}

func TestStrayNeedsDesiredStateAndIsQuietWhenOld(t *testing.T) {
	objs := withStrays()
	// no desired state: "not declared" cannot be told
	s := strayEnrich(t, objs, nil)
	if _, ok := s.Target.Labels[LabelStray]; ok || strings.Contains(s.Annotations[AnnotationState], "Stray") {
		t.Fatalf("stray reported without a desired state: %v %v", s.Target.Labels, s.Annotations)
	}
	// only an old stray in an otherwise healthy namespace adds no document
	old := healthy()
	old["items"] = append(old["items"], withStrays()["items"][len(healthy()["items"])+3]) // web-copy, 24h old
	s = strayEnrich(t, old, desiredOf(old))
	if txt, ok := s.Annotations[AnnotationState]; ok || s.Target.Labels[LabelStray] != "0" || s.Target.Labels[LabelStrayObjects] != "none" {
		t.Fatalf("old stray alone: %q %v", txt, s.Target.Labels)
	}
}

func TestStrayBounds(t *testing.T) {
	objs := healthy()
	for i := 0; i < strayMax+3; i++ {
		objs["items"] = append(objs["items"], map[string]any{"kind": "CronJob", "metadata": map[string]any{
			"name": "c" + strings.Repeat("x", i+1), "creationTimestamp": ts(-time.Minute)},
			"spec": map[string]any{"schedule": "* * * * *", "jobTemplate": map[string]any{"spec": map[string]any{"template": map[string]any{
				"spec": map[string]any{"containers": []any{map[string]any{"name": "h", "image": "img", "command": []any{strings.Repeat("a", 500)}}}}}}}}})
	}
	s := strayEnrich(t, objs, desiredOf(objs))
	txt := s.Annotations[AnnotationState]
	if strings.Count(txt, "Stray: CronJob") != strayMax || !strings.Contains(txt, "+3 more objects the repository does not declare") {
		t.Fatalf("not bounded:\n%s", txt)
	}
	if n := len(strings.Split(s.Target.Labels[LabelStrayObjects], "+")); s.Target.Labels[LabelStray] != "8" || n != strayMax {
		t.Errorf("labels %v", s.Target.Labels)
	}
	for _, line := range strings.Split(txt, "\n") {
		if strings.HasPrefix(line, "Stray:") && len(line) > 420 {
			t.Errorf("line of %d chars", len(line))
		}
	}
}

func TestStrayDeclaredByAnyKindAndUnknownCreator(t *testing.T) {
	objs := healthy()
	objs["items"] = append(objs["items"], map[string]any{"kind": "CronJob", "metadata": map[string]any{"name": "nightly", "creationTimestamp": ts(-time.Minute)},
		"spec": map[string]any{"schedule": "0 3 * * *", "suspend": true}})
	// declared: not a stray
	decl := desiredOf(objs, map[string]any{"kind": "CronJob", "metadata": map[string]any{"name": "nightly"}})
	if s := strayEnrich(t, objs, decl); s.Target.Labels[LabelStray] != "0" {
		t.Fatalf("declared CronJob listed: %v", s.Target.Labels)
	}
	// not declared, no managedFields (creator unknown): still listed, suspension shown
	s := strayEnrich(t, objs, desiredOf(objs))
	txt := s.Annotations[AnnotationState]
	if !strings.Contains(txt, "Stray: CronJob nightly") || !strings.Contains(txt, "(suspended)") || strings.Contains(txt, "created by") {
		t.Fatalf("text:\n%s", txt)
	}
}

func TestWithoutStraysLeavesThemOut(t *testing.T) {
	objs := withStrays()
	p := &Provider{Get: &fake{objs: objs}, Desired: desiredOf(objs), WithoutStrays: true, Now: func() time.Time { return t0 }}
	s := contract.Symptom{Kind: "oom", StartsAt: t0.Add(-5 * time.Minute),
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web"}}
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Target.Labels[LabelStray] != "0" || strings.Contains(s.Annotations[AnnotationState], "Stray:") {
		t.Errorf("strays must be left out: %v\n%s", s.Target.Labels, s.Annotations[AnnotationState])
	}
}
