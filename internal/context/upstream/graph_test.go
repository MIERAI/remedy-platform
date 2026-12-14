package upstream

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func edges(g Graph) string {
	var out []string
	for _, e := range g.Edges {
		out = append(out, e.From+">"+e.To)
	}
	return strings.Join(out, " ")
}

func TestBuildGraph(t *testing.T) {
	objs := append(world(),
		// fan-in: api also calls postgres; a cycle: cache calls api back; an external Service (no selector)
		dep("api2"), // not referenced
		map[string]any{"kind": "Service", "metadata": map[string]any{"name": "payments"}, "spec": map[string]any{"type": "ExternalName"}},
	)
	for i, o := range objs {
		if md, _ := o["metadata"].(map[string]any); md["name"] == "api" && o["kind"] == "Deployment" {
			objs[i] = dep("api", env("CACHE", "cache:6379"), env("DB_HOST", "postgres"), env("PAY_URL", "https://payments/charge"))
		}
		if md, _ := o["metadata"].(map[string]any); md["name"] == "cache" && o["kind"] == "Deployment" {
			objs[i] = dep("cache", env("BACKEND", "http://api:8080"))
		}
	}
	g := BuildGraph(objs, "shop", "web", 4, 12)
	var nodes []string
	for _, n := range g.Nodes {
		nodes = append(nodes, fmt.Sprintf("%s:%s@%d", n.Kind, n.Name, n.Depth))
	}
	if strings.Join(nodes, " ") != "Deployment:web@0 Deployment:api@1 Deployment:postgres@1 Deployment:cache@2 Service:payments@2" {
		t.Fatalf("nodes %v", nodes)
	}
	if got := edges(g); got != "web>api web>postgres api>cache api>postgres api>payments cache>api" {
		t.Fatalf("edges %s", got)
	}
	if n, _ := g.Node("postgres"); !reflect.DeepEqual(n.Services, []string{"postgres"}) || n.External() {
		t.Errorf("postgres %+v", n)
	}
	if n, _ := g.Node("payments"); !n.External() {
		t.Errorf("payments %+v", n)
	}
	if len(g.Unexpanded) != 0 {
		t.Errorf("unexpanded %v", g.Unexpanded)
	}
	if !reflect.DeepEqual(g.Deps("api"), []string{"cache", "postgres", "payments"}) {
		t.Errorf("deps %v", g.Deps("api"))
	}
	for _, e := range g.Edges {
		if strings.Contains(e.Via, "s3cr3t") || strings.Contains(e.Via, "postgres://") {
			t.Fatalf("a value leaked: %q", e.Via)
		}
	}
	// bounds: one hop leaves api and postgres unexpanded; two nodes leave web's other dependency out and web unexpanded
	if g := BuildGraph(objs, "shop", "web", 1, 12); edges(g) != "web>api web>postgres" || !reflect.DeepEqual(g.Unexpanded, []string{"api", "postgres"}) {
		t.Errorf("depth-bounded %s %v", edges(g), g.Unexpanded)
	}
	if g := BuildGraph(objs, "shop", "web", 4, 2); len(g.Nodes) != 2 || !reflect.DeepEqual(g.Unexpanded, []string{"api", "web"}) {
		t.Errorf("node-bounded %v %v", g.Nodes, g.Unexpanded)
	}
	// no graph: the target is not a workload of the repository
	if g := BuildGraph(objs, "shop", "nope", 4, 12); g.Nodes != nil {
		t.Errorf("unknown target %v", g)
	}
}
