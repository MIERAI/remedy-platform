package deploc

import (
	"reflect"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/context/upstream"
)

// graph: "a>b b>c" edges; the first name is the target; names starting with "ext" are external Services.
func graph(spec string, unexpanded ...string) upstream.Graph {
	g := upstream.Graph{Unexpanded: unexpanded}
	seen := map[string]bool{}
	node := func(n string) {
		if seen[n] {
			return
		}
		seen[n] = true
		kind := "Deployment"
		if strings.HasPrefix(n, "ext") {
			kind = "Service"
		}
		g.Nodes = append(g.Nodes, upstream.Node{Name: n, Kind: kind, Services: []string{n}})
	}
	for _, e := range strings.Fields(spec) {
		a, b, ok := strings.Cut(e, ">")
		node(a)
		if ok {
			node(b)
			g.Edges = append(g.Edges, upstream.Edge{From: a, To: b, Via: "env X"})
		}
	}
	return g
}

// hs: "name:signal" (signal "-" = healthy, "?" = not observed)
func hs(g upstream.Graph, spec ...string) map[string]Health {
	out := map[string]Health{}
	for _, n := range g.Nodes {
		out[n.Name] = Health{Known: true}
	}
	for _, s := range spec {
		n, sig, _ := strings.Cut(s, ":")
		switch sig {
		case "?":
			out[n] = Health{}
		case "-":
		default:
			out[n] = Health{Known: true, Signals: []string{sig}}
		}
	}
	return out
}

func TestLocalize(t *testing.T) {
	for _, c := range []struct {
		name, graph string
		unexpanded  []string
		health      []string
		verdict     string
		suspect     string
		path        string
		candidates  string
		healthyOn   string
	}{
		// chain: every node on the way is unhealthy; the deepest one with healthy dependencies is the suspect
		{name: "chain", graph: "web>api api>db db>cache", health: []string{"api:not_ready", "db:unschedulable"},
			verdict: VerdictSuspect, suspect: "db", path: "web>api>db", candidates: "db"},
		// unhealthy but its dependency is unhealthy: api is not the suspect, db is
		{name: "unhealthy-with-unhealthy-dep", graph: "web>api api>db", health: []string{"api:crashloop", "db:scaled_to_zero"},
			verdict: VerdictSuspect, suspect: "db", path: "web>api>db", candidates: "db"},
		// a healthy-looking node on the way (a shallow readiness probe): still the suspect, recorded
		{name: "healthy-middle", graph: "web>api api>db", health: []string{"db:missing"},
			verdict: VerdictSuspect, suspect: "db", path: "web>api>db", candidates: "db", healthyOn: "api"},
		// fan-in: web and api both call db
		{name: "fan-in", graph: "web>api web>db api>db", health: []string{"api:not_ready", "db:not_ready"},
			verdict: VerdictSuspect, suspect: "db", path: "web>db", candidates: "db"},
		// fan-out: two unhealthy leaves, neither depends on the other → abstain
		{name: "tie", graph: "web>api web>cache", health: []string{"api:not_ready", "cache:crashloop"},
			verdict: VerdictTie, candidates: "api+cache"},
		// a cycle of unhealthy nodes below the target → abstain
		{name: "cycle", graph: "web>api api>cache cache>api", health: []string{"api:not_ready", "cache:not_ready"},
			verdict: VerdictCycle, candidates: "api+cache"},
		// a cycle with one unhealthy member names it
		{name: "cycle-one-unhealthy", graph: "web>api api>cache cache>api", health: []string{"cache:crashloop"},
			verdict: VerdictSuspect, suspect: "cache", path: "web>api>cache", candidates: "cache", healthyOn: "api"},
		// the target calls back into itself through an unhealthy node: the target is in the cycle → abstain
		{name: "cycle-through-target", graph: "web>api api>web", health: []string{"api:not_ready"},
			verdict: VerdictCycle, candidates: "api+web"},
		// nothing below the target is unhealthy
		{name: "self", graph: "web>api api>db", verdict: VerdictSelf, suspect: "web", candidates: "web"},
		// external dependencies: one the platform cannot see under the suspect → abstain; one without endpoints is the suspect
		{name: "external-unobserved", graph: "web>db db>ext-pay", health: []string{"db:crashloop", "ext-pay:?"},
			verdict: VerdictUnobserved, suspect: "db", path: "web>db", candidates: "db"},
		{name: "external-down", graph: "web>db db>ext-pay", health: []string{"db:crashloop", "ext-pay:no_endpoints"},
			verdict: VerdictSuspect, suspect: "ext-pay", path: "web>db>ext-pay", candidates: "ext-pay"},
		// an unobserved external beside the path, not under the suspect, does not matter
		{name: "external-elsewhere", graph: "web>db web>ext-pay", health: []string{"db:crashloop", "ext-pay:?"},
			verdict: VerdictSuspect, suspect: "db", path: "web>db", candidates: "db"},
		// the suspect's own dependencies were not read (graph bounds)
		{name: "bounded", graph: "web>api api>db", unexpanded: []string{"db"}, health: []string{"db:not_ready"},
			verdict: VerdictBounded, suspect: "db", path: "web>api>db", candidates: "db", healthyOn: "api"},
		// no dependencies / no graph
		{name: "no-deps", graph: "web", verdict: VerdictNoDeps},
		{name: "no-graph", graph: "", verdict: VerdictNoGraph},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := graph(c.graph, c.unexpanded...)
			r := Localize(g, hs(g, c.health...))
			if r.Verdict != c.verdict || r.Suspect != c.suspect || strings.Join(r.Path, ">") != c.path ||
				strings.Join(r.Candidates, "+") != c.candidates || strings.Join(r.HealthyOnPath, "+") != c.healthyOn {
				t.Fatalf("got %+v", r)
			}
		})
	}
}

// Deterministic: the same graph and health give the same result, whatever the map order.
func TestLocalizeDeterministic(t *testing.T) {
	g := graph("web>a web>b a>c b>c c>d", "x")
	h := hs(g, "a:not_ready", "b:not_ready", "c:not_ready")
	first := Localize(g, h)
	for i := 0; i < 50; i++ {
		if r := Localize(g, h); !reflect.DeepEqual(r, first) {
			t.Fatalf("run %d: %+v != %+v", i, r, first)
		}
	}
	if first.Verdict != VerdictSuspect || first.Suspect != "c" {
		t.Fatalf("%+v", first)
	}
}
