package deploc

import (
	"sort"

	"github.com/MIERAI/remedy-platform/internal/context/upstream"
)

// Verdicts of a localization (LabelVerdict).
const (
	VerdictSuspect    = "suspect"    // decisive: one unhealthy node, every dependency of it healthy, not the target
	VerdictSelf       = "self"       // the deepest unhealthy node is the target itself: nothing to add
	VerdictTie        = "tie"        // several unhealthy nodes, none depending on another: no single suspect
	VerdictCycle      = "cycle"      // the deepest unhealthy nodes depend on each other: no single suspect
	VerdictBounded    = "bounded"    // the suspect's own dependencies were not read (graph bounds)
	VerdictUnobserved = "unobserved" // a dependency of the suspect has no health the platform can see (external, unread)
	VerdictNoDeps     = "no_deps"    // the target depends on nothing the repository shows
	VerdictNoGraph    = "no_graph"   // the target is not a workload of the rendered repository
	VerdictNoHealth   = "no_health"  // the live state could not be read
)

// Health: what the live state says about one node.
type Health struct {
	Known   bool     // the platform can see this node's health (false: an external Service without endpoints to read)
	Signals []string // why it is unhealthy (sorted; empty = healthy)
}

// Unhealthy: a known node with a signal.
func (h Health) Unhealthy() bool { return h.Known && len(h.Signals) > 0 }

// Result: a localization.
type Result struct {
	Verdict    string
	Suspect    string   // VerdictSuspect (and the abstentions that name one candidate): the node
	Path       []string // target … suspect (shortest, by edges)
	Candidates []string // the deepest unhealthy nodes (sorted)
	Unhealthy  []string // every unhealthy node of the graph, the target included (graph order)
	// Healthy path: nodes on the path between the target and the suspect that look healthy (the fault reached the
	// target through a node whose own signals do not show it: a shallow readiness probe, an unexported error).
	HealthyOnPath []string
	// Unobserved: dependencies (transitive) of the suspect without a visible health; Bounded: whose dependencies
	// were not read.
	Unobserved, Bounded []string
}

// Localize: consistency-based localization on the dependency graph (a single-fault reading of Reiter's diagnosis
// from first principles, on MicroRCA's anomalous subgraph): the target is unhealthy (it alerted); an unhealthy node
// none of whose dependencies — direct or through others — is unhealthy is the deepest explanation of the target's
// symptom. Exactly one such node, other than the target, with every dependency of it known healthy → the suspect.
// Several (a tie), several of them in one cycle, or a suspect whose dependencies the platform cannot see → abstain.
//
// Strongly connected components make cycles explicit: a component is unhealthy when one of its members is; a
// candidate component reaches no other unhealthy component. A cycle with one unhealthy member still names it.
func Localize(g upstream.Graph, health map[string]Health) Result {
	if len(g.Nodes) == 0 {
		return Result{Verdict: VerdictNoGraph}
	}
	target := g.Nodes[0].Name
	h := func(n string) Health {
		if n == target {
			x := health[n]
			x.Known = true
			if len(x.Signals) == 0 {
				x.Signals = []string{"alert"}
			}
			return x
		}
		return health[n]
	}
	var r Result
	for _, n := range g.Nodes {
		if h(n.Name).Unhealthy() {
			r.Unhealthy = append(r.Unhealthy, n.Name)
		}
	}
	if len(g.Nodes) == 1 {
		r.Verdict = VerdictNoDeps
		return r
	}
	adj := map[string][]string{}
	for _, e := range g.Edges {
		adj[e.From] = append(adj[e.From], e.To)
	}
	comp, comps := scc(g, adj)
	// reach[c]: components reachable from component c (itself excluded)
	reach := make([]map[int]bool, len(comps))
	var visit func(c int) map[int]bool
	visit = func(c int) map[int]bool {
		if reach[c] != nil {
			return reach[c]
		}
		reach[c] = map[int]bool{}
		for _, n := range comps[c] {
			for _, d := range adj[n] {
				dc := comp[d]
				if dc == c {
					continue
				}
				reach[c][dc] = true
				for x := range visit(dc) {
					reach[c][x] = true
				}
			}
		}
		return reach[c]
	}
	unhealthyComp := func(c int) bool {
		for _, n := range comps[c] {
			if h(n).Unhealthy() {
				return true
			}
		}
		return false
	}
	var cand []int
	for c := range comps {
		if !unhealthyComp(c) {
			continue
		}
		deeper := false
		for x := range visit(c) {
			deeper = deeper || unhealthyComp(x)
		}
		if !deeper {
			cand = append(cand, c)
		}
	}
	for _, c := range cand {
		for _, n := range comps[c] {
			if h(n).Unhealthy() {
				r.Candidates = append(r.Candidates, n)
			}
		}
	}
	sort.Strings(r.Candidates)
	switch {
	case len(cand) > 1:
		r.Verdict = VerdictTie
		return r
	case len(r.Candidates) > 1:
		r.Verdict = VerdictCycle
		return r
	case len(r.Candidates) == 0: // cannot happen: the target is unhealthy
		r.Verdict = VerdictSelf
		return r
	}
	s := r.Candidates[0]
	r.Suspect = s
	if s == target {
		r.Verdict = VerdictSelf
		return r
	}
	r.Path = shortestPath(adj, target, s)
	for _, n := range r.Path[1 : len(r.Path)-1] {
		if !h(n).Unhealthy() {
			r.HealthyOnPath = append(r.HealthyOnPath, n)
		}
	}
	unexpanded := map[string]bool{}
	for _, n := range g.Unexpanded {
		unexpanded[n] = true
	}
	below := map[string]bool{s: true}
	for x := range visit(comp[s]) {
		for _, n := range comps[x] {
			below[n] = true
		}
	}
	for _, n := range comps[comp[s]] {
		below[n] = true
	}
	for _, n := range g.Nodes { // graph order: deterministic
		if !below[n.Name] {
			continue
		}
		if unexpanded[n.Name] {
			r.Bounded = append(r.Bounded, n.Name)
		}
		if n.Name != s && !h(n.Name).Known {
			r.Unobserved = append(r.Unobserved, n.Name)
		}
	}
	switch {
	case len(r.Bounded) > 0:
		r.Verdict = VerdictBounded
	case len(r.Unobserved) > 0:
		r.Verdict = VerdictUnobserved
	default:
		r.Verdict = VerdictSuspect
	}
	return r
}

// scc: Tarjan's strongly connected components over the graph's nodes (in graph order: deterministic numbering).
func scc(g upstream.Graph, adj map[string][]string) (map[string]int, [][]string) {
	index, low, onStack := map[string]int{}, map[string]int{}, map[string]bool{}
	comp := map[string]int{}
	var comps [][]string
	var stack []string
	next := 0
	var strong func(v string)
	strong = func(v string) {
		index[v], low[v] = next, next
		next++
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range adj[v] {
			if _, seen := index[w]; !seen {
				strong(w)
				low[v] = min(low[v], low[w])
			} else if onStack[w] {
				low[v] = min(low[v], index[w])
			}
		}
		if low[v] == index[v] {
			var c []string
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp[w] = len(comps)
				c = append(c, w)
				if w == v {
					break
				}
			}
			comps = append(comps, c)
		}
	}
	for _, n := range g.Nodes {
		if _, seen := index[n.Name]; !seen {
			strong(n.Name)
		}
	}
	return comp, comps
}

// shortestPath: breadth first from a to b over adj (a, b included); a and b when b is not reachable.
func shortestPath(adj map[string][]string, a, b string) []string {
	prev := map[string]string{a: ""}
	q := []string{a}
	for len(q) > 0 {
		n := q[0]
		q = q[1:]
		if n == b {
			break
		}
		for _, d := range adj[n] {
			if _, ok := prev[d]; !ok {
				prev[d] = n
				q = append(q, d)
			}
		}
	}
	if _, ok := prev[b]; !ok {
		return []string{a, b}
	}
	var out []string
	for n := b; n != ""; n = prev[n] {
		out = append([]string{n}, out...)
	}
	return out
}
