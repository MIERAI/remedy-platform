package workloadspec

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestConfigRefs(t *testing.T) {
	obj := map[string]any{"kind": "Deployment", "spec": map[string]any{"template": map[string]any{"spec": map[string]any{
		"containers": []any{map[string]any{"name": "worker",
			"env": []any{
				map[string]any{"name": "A", "value": "1"},
				map[string]any{"name": "B", "valueFrom": map[string]any{"configMapKeyRef": map[string]any{"name": "settings", "key": "b"}}},
				map[string]any{"name": "C", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "creds", "key": "c"}}},
			},
			"envFrom": []any{
				map[string]any{"configMapRef": map[string]any{"name": "settings"}},
				map[string]any{"secretRef": map[string]any{"name": "overrides"}},
			}}},
		"volumes": []any{
			map[string]any{"name": "v1", "configMap": map[string]any{"name": "files"}},
			map[string]any{"name": "v2", "secret": map[string]any{"secretName": "tls"}},
			map[string]any{"name": "v3", "projected": map[string]any{"sources": []any{map[string]any{"configMap": map[string]any{"name": "proj"}}}}},
			map[string]any{"name": "v4", "emptyDir": map[string]any{}},
		}}}}}
	want := []string{"ConfigMap/files", "ConfigMap/proj", "ConfigMap/settings", "Secret/creds", "Secret/overrides", "Secret/tls"}
	if got := ConfigRefs(obj); !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
	declared := []map[string]any{{"kind": "ConfigMap", "metadata": map[string]any{"name": "settings"}}}
	if got := ConfigRefsLabel(want, declared); got != "ConfigMap/files+ConfigMap/proj+ConfigMap/settings:repo+Secret/creds+Secret/overrides+Secret/tls" {
		t.Fatalf("label %q", got)
	}
	if got := ConfigRefsLabel(nil, nil); got != "none" {
		t.Fatalf("none: %q", got)
	}
	if ConfigRefs(map[string]any{"kind": "Service"}) != nil {
		t.Fatal("no pod template: no references")
	}
}

// the label is written only with the switch on; off, the labels are as before
func TestEnrichConfigRefsSwitch(t *testing.T) {
	src, _ := filepath.Abs("../../fixer/gitops/testdata/repo")
	sym := func() contract.Symptom {
		return contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "storefront-dev", Name: "api", Repo: "/r"}}
	}
	off, on := sym(), sym()
	if err := New(copyForge{src}).Enrich(context.Background(), &off); err != nil {
		t.Fatal(err)
	}
	p := New(copyForge{src})
	p.ConfigRefs = true
	if err := p.Enrich(context.Background(), &on); err != nil {
		t.Fatal(err)
	}
	if _, ok := off.Target.Labels[LabelConfigRefs]; ok {
		t.Fatalf("off: %v", off.Target.Labels)
	}
	if on.Target.Labels[LabelConfigRefs] == "" {
		t.Fatalf("on: no label in %v", on.Target.Labels)
	}
	delete(on.Target.Labels, LabelConfigRefs)
	if !reflect.DeepEqual(off.Target.Labels, on.Target.Labels) || !reflect.DeepEqual(off.Annotations, on.Annotations) {
		t.Fatalf("on changed more than its label:\n%v\n%v", off.Target.Labels, on.Target.Labels)
	}
}
