package kubestate

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestDriftOf(t *testing.T) {
	var live map[string][]map[string]any
	if err := json.Unmarshal([]byte(liveJSON), &live); err != nil {
		t.Fatal(err)
	}
	var desired []map[string]any
	if err := yaml.Unmarshal([]byte(desiredYAML), &desired); err != nil {
		t.Fatal(err)
	}
	p := &Provider{Get: &fake{objs: live}, Desired: func(context.Context, contract.Symptom) ([]map[string]any, error) { return desired, nil }}
	s := contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "api"}}
	// still drifted (replicas 0, desired 2): the diffs
	if d, err := p.DriftOf(context.Background(), s, "Deployment", "api"); err != nil || !strings.Contains(strings.Join(d, ";"), "replicas 0 (desired 2)") {
		t.Fatalf("api: %v %v", d, err)
	}
	// web: its only difference is replicas 1 (desired 2); an object that matches: nothing
	if d, err := p.DriftOf(context.Background(), s, "Deployment", "scaled"); err != nil || len(d) != 0 {
		t.Fatalf("scaled (HPA-owned replicas): %v %v", d, err)
	}
	// a kind the check does not compare, an object the repository does not declare, no desired state: errors, never "gone"
	for _, c := range []struct{ kind, name string }{{"ConfigMap", "c"}, {"Deployment", "nope"}} {
		if _, err := p.DriftOf(context.Background(), s, c.kind, c.name); err == nil {
			t.Errorf("%s/%s: no error", c.kind, c.name)
		}
	}
	if _, err := (&Provider{Get: &fake{objs: live}}).DriftOf(context.Background(), s, "Deployment", "api"); err == nil {
		t.Error("no desired state: no error")
	}
}
