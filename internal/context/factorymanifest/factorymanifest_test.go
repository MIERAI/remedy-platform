package factorymanifest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func provider() *Provider {
	return New(Config{File: "testdata/manifest.json", Repo: "inventory", Root: "testdata/project", ProjectDir: "inventory"})
}

func TestEnrichFactoryAPI(t *testing.T) {
	s := contract.Symptom{Kind: "hotkey-skew", Target: contract.Target{Kind: "factory-api", API: "inventory.adjust-stock", Namespace: "remedy-lab"}}
	if err := provider().Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		LabelProcedure:  "/inventory.inventory.v1.InventoryService/AdjustStock",
		LabelAPIKind:    "write",
		LabelFactory:    "command",
		LabelQPS:        "20",
		LabelP99:        "0.5",
		LabelDesignFile: "inventory/design/inventory/AdjustStock.yaml",
		LabelConcurrent: "",
		LabelProjectDir: "inventory",
	}
	for k, v := range want {
		if got, ok := s.Target.Labels[k]; !ok || got != v {
			t.Errorf("%s = %q (set %v), want %q", k, got, ok, v)
		}
	}
	if s.Target.Repo != "inventory" || s.Target.Kind != "factory-api" || s.Target.Namespace != "remedy-lab" {
		t.Fatalf("target %+v", s.Target)
	}
}

func TestEnrichConcurrentAndQuery(t *testing.T) {
	p := provider()
	s := contract.Symptom{Target: contract.Target{API: "inventory.consume-stock"}}
	_ = p.Enrich(context.Background(), &s)
	if s.Target.Labels[LabelConcurrent] != "是" || s.Target.Labels[LabelQPS] != "200" {
		t.Fatalf("labels %v", s.Target.Labels)
	}
	s = contract.Symptom{Target: contract.Target{API: "inventory.get-stock"}}
	_ = p.Enrich(context.Background(), &s)
	if s.Target.Labels[LabelAPIKind] != "query" || s.Target.Labels[LabelQPS] != "50" || s.Target.Labels[LabelP99] != "0.3" {
		t.Fatalf("labels %v", s.Target.Labels)
	}
}

func TestEnrichByProcedureAndUnknown(t *testing.T) {
	p := provider()
	s := contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "x"}, Labels: map[string]string{"procedure": "/inventory.inventory.v1.InventoryService/AdjustStock"}}
	_ = p.Enrich(context.Background(), &s)
	if s.Target.API != "inventory.adjust-stock" || s.Target.Kind != "factory-api" {
		t.Fatalf("by procedure: %+v", s.Target)
	}
	s = contract.Symptom{Target: contract.Target{Kind: "k8s-workload", API: "other.api"}}
	_ = p.Enrich(context.Background(), &s)
	if s.Target.Kind != "k8s-workload" || s.Target.Labels != nil {
		t.Fatalf("unknown API must be left alone: %+v", s.Target)
	}
}

func TestNamespaceDefaults(t *testing.T) {
	p := New(Config{File: "testdata/manifest.json", Repo: "r", Namespace: "remedy-lab", Name: "inventory"})
	s := contract.Symptom{Target: contract.Target{API: "inventory.adjust-stock"}}
	_ = p.Enrich(context.Background(), &s)
	if s.Target.Namespace != "remedy-lab" || s.Target.Name != "inventory" {
		t.Fatalf("%+v", s.Target)
	}
	s = contract.Symptom{Target: contract.Target{API: "inventory.adjust-stock", Namespace: "other", Name: "x"}}
	_ = p.Enrich(context.Background(), &s)
	if s.Target.Namespace != "other" || s.Target.Name != "x" {
		t.Fatal("alert labels must win over defaults")
	}
}

func TestConcurrentAPIs(t *testing.T) {
	ts, err := provider().ConcurrentAPIs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 1 || ts[0].API != "inventory.consume-stock" || ts[0].Repo != "inventory" {
		t.Fatalf("%+v", ts)
	}
}

func TestNoRootNoConcurrent(t *testing.T) {
	p := New(Config{File: "testdata/manifest.json", Repo: "r"})
	i, ok, err := p.Lookup("inventory.consume-stock")
	if err != nil || !ok || i.Concurrent != "" || i.DesignFile != "design/inventory/ConsumeStock.yaml" {
		t.Fatalf("%+v %v %v", i, ok, err)
	}
}

func TestReloadAndErrors(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "m.json")
	if err := os.WriteFile(f, []byte(`{"schema":"factory.api-manifest/v1","apis":[{"id":"a.b","rpc":"x.v1.S/B","kind":"get_by_id"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	p := New(Config{File: f, Repo: "r"})
	if _, ok, _ := p.Lookup("a.b"); !ok {
		t.Fatal("a.b missing")
	}
	later := time.Now().Add(2 * time.Second)
	if err := os.WriteFile(f, []byte(`{"schema":"factory.api-manifest/v1","apis":[{"id":"a.c","rpc":"x.v1.S/C","kind":"command"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(f, later, later)
	if _, ok, _ := p.Lookup("a.c"); !ok {
		t.Fatal("manifest not reloaded")
	}
	if err := os.WriteFile(f, []byte(`{"schema":"factory.api-manifest/v2","apis":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(f, later.Add(time.Second), later.Add(time.Second))
	if _, _, err := p.Lookup("a.c"); err == nil {
		t.Fatal("wrong schema accepted")
	}
	if err := New(Config{File: filepath.Join(dir, "none.json")}).Enrich(context.Background(), &contract.Symptom{}); err == nil {
		t.Fatal("missing file accepted")
	}
	// the same API in two manifests is a configuration error
	g := filepath.Join(dir, "g.json")
	_ = os.WriteFile(g, []byte(`{"schema":"factory.api-manifest/v1","apis":[{"id":"a.b","rpc":"x.v1.S/B","kind":"get_by_id"}]}`), 0o644)
	if _, _, err := New(Config{File: g}, Config{File: g}).Lookup("a.b"); err == nil {
		t.Fatal("duplicate API accepted")
	}
}

func TestAPIKind(t *testing.T) {
	for k, want := range map[string]string{"get_by_id": "query", "list_keyset": "query", "compute": "query", "command": "write", "message": "write", "machine": "write", "new_thing": ""} {
		if got := APIKind(k); got != want {
			t.Errorf("%s: %q want %q", k, got, want)
		}
	}
	if q, _ := Defaults("", ""); q != 0 {
		t.Fatal("unknown kind must have no defaults")
	}
}
