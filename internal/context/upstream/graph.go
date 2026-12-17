package upstream

import (
	"context"
	"sort"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/recentchange"
	"github.com/MIERAI/remedy-platform/internal/context/workloadspec"
)

// The dependency graph as a whole (for dependency localization, internal/deploc): Dependencies walks a tree (each
// workload once, the first way it is reached); a localization needs every edge — two callers of one database (fan-in),
// a workload that calls back (a cycle) — and the Services it is reached through (their endpoints are part of its health).

// Node: a workload of the graph, or a Service of the namespace that selects no declared workload (an external
// dependency: ExternalName, manual endpoints, a selector nothing in the repository matches).
type Node struct {
	Name     string   // workload name; for an external dependency the Service's name
	Kind     string   // Deployment | StatefulSet | DaemonSet | Service (external)
	Services []string // the Services the graph reaches it through (sorted)
	Depth    int      // hops from the target (0 = the target)
}

// External: the node is a Service that selects no declared workload.
func (n Node) External() bool { return n.Kind == "Service" }

// Edge: From depends on To (Via: where From's configuration names the Service, as in Dep.Via without the "via" prefix).
type Edge struct{ From, To, Via string }

// Graph: the target's dependency graph from the repository.
type Graph struct {
	Nodes []Node // the target first, then breadth first
	Edges []Edge // in discovery order
	// Unexpanded: nodes whose own dependencies were not read (maxDepth or maxNodes reached): what they depend on is not
	// known.
	Unexpanded []string
}

// Node returns the node called name.
func (g Graph) Node(name string) (Node, bool) {
	for _, n := range g.Nodes {
		if n.Name == name {
			return n, true
		}
	}
	return Node{}, false
}

// Deps: the names of the nodes name depends on, in edge order.
func (g Graph) Deps(name string) []string {
	var out []string
	for _, e := range g.Edges {
		if e.From == name {
			out = append(out, e.To)
		}
	}
	return out
}

// BuildGraph: the workloads (and external Services) the target reaches through Services its configuration names,
// breadth first, at most maxDepth hops and maxNodes nodes (the target included), with every edge among them. nil
// Nodes when the target is not a workload of objs.
func BuildGraph(objs []map[string]any, namespace, target string, maxDepth, maxNodes int) Graph {
	idx := index(objs)
	if idx.workloads[target] == nil {
		return Graph{}
	}
	g := Graph{Nodes: []Node{{Name: target, Kind: kindOf(idx.workloads[target]), Depth: 0}}}
	pos := map[string]int{target: 0}
	svcs := map[string]map[string]bool{}
	frontier := []string{target}
	for depth := 1; len(frontier) > 0; depth++ {
		if depth > maxDepth {
			g.Unexpanded = append(g.Unexpanded, frontier...)
			break
		}
		var next []string
		for fi, from := range frontier {
			w := idx.workloads[from]
			if w == nil { // an external Service: nothing to read
				continue
			}
			full := false
			for _, h := range idx.hosts(w, namespace) {
				to, kind := idx.selected(h.service), ""
				if to == "" {
					to, kind = h.service, "Service"
				} else {
					kind = kindOf(idx.workloads[to])
				}
				if _, ok := pos[to]; !ok {
					if len(g.Nodes) >= maxNodes {
						full = true
						continue
					}
					pos[to] = len(g.Nodes)
					g.Nodes = append(g.Nodes, Node{Name: to, Kind: kind, Depth: depth})
					if kind != "Service" {
						next = append(next, to)
					}
				}
				if svcs[to] == nil {
					svcs[to] = map[string]bool{}
				}
				svcs[to][h.service] = true
				if to != from {
					g.Edges = append(g.Edges, Edge{From: from, To: to, Via: h.via + " → Service " + h.service})
				}
			}
			if full {
				g.Unexpanded = append(g.Unexpanded, frontier[fi])
			}
		}
		frontier = next
	}
	for i := range g.Nodes {
		for s := range svcs[g.Nodes[i].Name] {
			g.Nodes[i].Services = append(g.Nodes[i].Services, s)
		}
		sort.Strings(g.Nodes[i].Services)
	}
	sort.Strings(g.Unexpanded)
	return g
}

func kindOf(o map[string]any) string {
	k, _ := o["kind"].(string)
	return k
}

// WorkloadChange: the recent-change finding of one workload of the target's namespace, the same the upstream facts give
// each dependency: its repository facts (repoFacts over the checkout dir; nil = workloadspec.RepoFacts), the rollout
// after it (changes.FindWithin) and the gitops fact ("1" = a commit changed it and its rollout followed before the
// symptom; "" when the change could not be read). targetLabels: the symptom target's labels; the lookback and the
// repository commit are cut at the target's baseline when it has one (recent_change.baseline_markers, the same cut
// as the target's own finding: recentchange.LookbackFor, workloadspec.CutAtBaseline), else the configured lookback,
// as before. text: the record and the fact's line, for a document.
func WorkloadChange(ctx context.Context, changes *recentchange.Provider, repoFacts func(dir, namespace, name string, startsAt time.Time) map[string]string,
	dir, namespace, workload string, startsAt time.Time, targetLabels map[string]string) (fact string, labels map[string]string, text string, err error) {
	full, sync := changes.Lookback, changes.SyncWindow
	if full <= 0 {
		full = recentchange.DefaultLookback
	}
	if sync <= 0 {
		sync = recentchange.DefaultSyncWindow
	}
	lookback := changes.LookbackFor(targetLabels)
	c, err := changes.FindWithin(ctx, namespace, workload, startsAt, lookback)
	if err != nil {
		return "", nil, "", err
	}
	text = c.Text(namespace, workload, startsAt, lookback)
	if lookback != full {
		if text != "" && text[len(text)-1] != '\n' {
			text += "\n"
		}
		text += recentchange.BaselineLine(lookback)
	}
	if repoFacts == nil {
		repoFacts = workloadspec.RepoFacts
	}
	labels = workloadspec.CutAtBaseline(repoFacts(dir, namespace, workload, startsAt), targetLabels)
	fact, line := recentchange.GitopsFact(labels, c, lookback, sync)
	if line != "" {
		if text != "" && text[len(text)-1] != '\n' {
			text += "\n"
		}
		text += line
	}
	return fact, labels, text, nil
}
