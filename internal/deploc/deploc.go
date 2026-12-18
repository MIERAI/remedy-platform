// Package deploc: dependency-based localization (remedy.yaml dep_localization, default off; 2026-12-14).
//
// When the culprit is a workload the alerting one depends on and that workload raised no alert of its own, only the
// caller's SLO alerts fire, and a diagnosis that looks at the alerting workload names the alerting workload. This
// package walks the dependency graph down from it and names the deepest unhealthy node whose own dependencies are
// healthy (consistency-based diagnosis on a dependency graph; Localize). Two pieces, each self-contained:
//
//   - Provider (a port.ContextProvider: symptom in → a document and labels). The graph comes from the repository —
//     upstream.BuildGraph over the rendered environment (#163's discovery: Services named as hosts in env / args /
//     ConfigMaps / Secrets, read only in memory) — and the health of each node from one read-only `kubectl get` of the
//     namespace (ready replicas, pods' waiting reasons, recent restarts, Service endpoints) plus, with a Prometheus
//     source, the kubelet's probe failures and firing alerts. For a decisive suspect: its own repository commit and
//     rollout (upstream.WorkloadChange), the same finding the target gets for itself.
//   - Stage (labels in → a conclusion with reasons, or abstain): the model-free diagnosis's conclusion when no rule
//     matched and no model is configured. Report-only: it names the upstream object as the cause and the alerting
//     incident as its symptom (diagnosis.target = the upstream workload), never acts on the alerting workload, and
//     by default does not revert the upstream commit — revert-change acts on the proposal's target, which is the
//     symptom's workload for that op unless the fix names another workload, and the gap is written into the reason.
//     With action_policy.revert_upstream (Stage.Fixes.RevertUpstream) a suspect workload with its own repository commit
//     and rollout (the Provider's change finding) instead gets revert-change with fields kind / name — the proposal
//     then targets the suspect (propose.ChangedTarget) — when the axis rules revert for its place (axisrules.Decide
//     over that workload's facts); verification stays on the alerting symptom.
//
// Without the block nothing is built: labels, documents and diagnoses are byte for byte as before.
package deploc

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/recentchange"
	"github.com/MIERAI/remedy-platform/internal/context/upstream"
	"github.com/MIERAI/remedy-platform/internal/context/workloadspec"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/gitops"
)

// Config: remedy.yaml dep_localization (the block present = on).
type Config struct {
	// Source: the Prometheus source for probe failures and firing alerts ("" = the live Kubernetes state only).
	Source string `yaml:"source,omitempty"`
	// MaxDepth / MaxNodes: graph bounds (hops from the target; nodes, the target included). Defaults 4 / 12.
	MaxDepth int `yaml:"max_depth,omitempty"`
	MaxNodes int `yaml:"max_nodes,omitempty"`
	// Where: the conclusion's place — "suspect" (default: the suspect's own place when its signals tell it, else
	// dependency) or "caller" (always dependency: the place as seen from the alerting workload).
	Where string `yaml:"where,omitempty"`
}

// Check: the block's values and what it needs (the graph comes from the rendered repository, the health from the
// Kubernetes API).
func (c *Config) Check(kubeState, workloadSpec bool) error {
	if c == nil {
		return nil
	}
	if !kubeState || !workloadSpec {
		return fmt.Errorf("dep_localization needs kube_state and workload_spec: true (graph from the rendered repository, health from the Kubernetes API)")
	}
	if c.MaxDepth < 0 || c.MaxDepth > 8 || c.MaxNodes < 0 || c.MaxNodes > 40 {
		return fmt.Errorf("dep_localization: max_depth 0..8, max_nodes 0..40 (0 = default)")
	}
	switch c.Where {
	case "", "suspect", "caller":
	default:
		return fmt.Errorf("dep_localization.where: suspect or caller, not %q", c.Where)
	}
	return nil
}

// Defaults.
const (
	DefaultMaxDepth = 4
	DefaultMaxNodes = 12
	// RestartWindow: a restart counts from this long before the symptom start (a reset's restarts long before are not
	// this fault's).
	RestartWindow = 5 * time.Minute
)

// Labels (only with the block).
const (
	LabelVerdict    = "remedy_deploc"            // Verdict*
	LabelSuspect    = "remedy_deploc_suspect"    // <Kind>/<name> of the suspect / single candidate ("none")
	LabelPath       = "remedy_deploc_path"       // target>…>suspect ("" without a suspect)
	LabelSignals    = "remedy_deploc_signals"    // the suspect's signals, "+"-joined ("none")
	LabelUnhealthy  = "remedy_deploc_unhealthy"  // unhealthy nodes of the graph, "+"-joined ("none")
	LabelCandidates = "remedy_deploc_candidates" // the deepest unhealthy nodes, "+"-joined ("none")
	LabelHealthyOn  = "remedy_deploc_healthy_on_path"
	LabelChange     = "remedy_deploc_change" // the suspect's repository finding: 1 = a commit and its rollout before the symptom; 0; "" = not read
	LabelCommit     = "remedy_deploc_commit" // that commit (short), "" otherwise
	LabelPaths      = "remedy_deploc_paths"  // its field paths ("" = not known)
)

// Annotation: the document (dependencies) for the model and the report.
const Annotation = "remedy.dependencies"

// Provider: see the package doc.
type Provider struct {
	Forge   workloadspec.Checkouter
	Live    Getter
	Prom    Vectorer               // optional
	Changes *recentchange.Provider // optional: the suspect's change facts
	// Render / RepoFacts: tests (defaults gitops.RenderAll, workloadspec.RepoFacts).
	Render    func(dir, namespace, name string) ([]map[string]any, error)
	RepoFacts func(dir, namespace, name string, startsAt time.Time) map[string]string
	MaxDepth  int
	MaxNodes  int
	Now       func() time.Time
}

var dnsRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// Enrich implements port.ContextProvider.
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	t := s.Target
	if t.Kind != "k8s-workload" || t.Repo == "" || !dnsRe.MatchString(t.Namespace) || !dnsRe.MatchString(t.Name) || s.StartsAt.IsZero() {
		return nil
	}
	dir, err := p.Forge.Checkout(ctx, t.Repo)
	if err != nil {
		return fmt.Errorf("deploc: checkout %s: %w", t.Repo, err)
	}
	defer os.RemoveAll(dir)
	render := p.Render
	if render == nil {
		render = gitops.RenderAll
	}
	objs, err := render(dir, t.Namespace, t.Name)
	if err != nil {
		return fmt.Errorf("deploc: render: %w", err)
	}
	g := upstream.BuildGraph(objs, t.Namespace, t.Name, or(p.MaxDepth, DefaultMaxDepth), or(p.MaxNodes, DefaultMaxNodes))
	if len(g.Nodes) <= 1 {
		r := Result{Verdict: VerdictNoGraph}
		if len(g.Nodes) == 1 {
			r = Result{Verdict: VerdictNoDeps, Unhealthy: []string{t.Name}}
		}
		setLabels(s, r, g, nil, nil, "")
		return nil
	}
	raw, err := p.Live.Get(ctx, t.Namespace, LiveKinds...)
	var l live
	if err == nil {
		l, err = parseLive(raw)
	}
	if err != nil {
		setLabels(s, Result{Verdict: VerdictNoHealth}, g, nil, nil, "")
		return fmt.Errorf("deploc: live state: %w", err)
	}
	var extra map[string][]string
	promNote := ""
	if p.Prom != nil {
		at := contract.EvalAt(*s)
		if at.IsZero() {
			at = p.now()
		}
		if extra, err = promSignals(ctx, p.Prom, t.Namespace, at, g, l); err != nil {
			promNote = "probe failures and alerts could not be read: " + err.Error()
			extra = nil
		}
	}
	health := healthOf(g, l, s.StartsAt.Add(-RestartWindow), extra)
	r := Localize(g, health)
	var ch *change
	if r.Verdict == VerdictSuspect && p.Changes != nil {
		if n, _ := g.Node(r.Suspect); !n.External() {
			fact, labels, text, err := upstream.WorkloadChange(ctx, p.Changes, p.RepoFacts, dir, t.Namespace, r.Suspect, s.StartsAt, s.Target.Labels)
			ch = &change{fact: fact, labels: labels, text: text, err: err}
		}
	}
	setLabels(s, r, g, health, ch, promNote)
	return nil
}

type change struct {
	fact   string
	labels map[string]string
	text   string
	err    error
}

func (p *Provider) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now().UTC()
}

func or(v, d int) int {
	if v > 0 {
		return v
	}
	return d
}

// setLabels writes the labels and, when there is a graph, the document.
func setLabels(s *contract.Symptom, r Result, g upstream.Graph, health map[string]Health, ch *change, promNote string) {
	labels := make(map[string]string, len(s.Target.Labels)+10)
	for k, v := range s.Target.Labels {
		labels[k] = v
	}
	suspect := "none"
	one := r.Suspect
	if one == "" && len(r.Candidates) == 1 {
		one = r.Candidates[0]
	}
	if one != "" {
		n, _ := g.Node(one)
		suspect = n.Kind + "/" + one
	}
	labels[LabelVerdict] = r.Verdict
	labels[LabelSuspect] = suspect
	labels[LabelPath] = strings.Join(r.Path, ">")
	labels[LabelSignals] = "none"
	if one != "" {
		labels[LabelSignals] = joinOr(health[one].Signals, "+", "none")
	}
	labels[LabelUnhealthy] = joinOr(r.Unhealthy, "+", "none")
	labels[LabelCandidates] = joinOr(r.Candidates, "+", "none")
	labels[LabelHealthyOn] = joinOr(r.HealthyOnPath, "+", "none")
	labels[LabelChange], labels[LabelCommit], labels[LabelPaths] = "", "", ""
	if ch != nil && ch.err == nil {
		labels[LabelChange] = ch.fact
		if ch.fact == "1" {
			labels[LabelCommit] = ch.labels[contract.LabelRepoCommit]
			labels[LabelPaths] = ch.labels[contract.LabelRepoCommitPaths]
		}
	}
	s.Target.Labels = labels
	if len(g.Nodes) <= 1 || health == nil {
		return
	}
	ann := make(map[string]string, len(s.Annotations)+1)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	ann[Annotation] = document(s.Target.Name, r, g, health, ch, promNote)
	s.Annotations = ann
}

// document: the graph, each node's health and the localization, as text (names, kinds, signals; no values).
func document(target string, r Result, g upstream.Graph, health map[string]Health, ch *change, promNote string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Dependency graph of %s (from the repository: Services its configuration names as hosts; health from the Kubernetes API now):\n", target)
	for _, e := range g.Edges {
		fmt.Fprintf(&b, "  %s → %s (%s)\n", e.From, e.To, e.Via)
	}
	b.WriteString("Health:\n")
	for _, n := range g.Nodes {
		h := health[n.Name]
		state := "healthy"
		switch {
		case n.Name == target:
			state = "alerting"
			if len(h.Signals) > 0 {
				state += ", " + strings.Join(h.Signals, ", ")
			}
		case !h.Known:
			state = "not observed (external dependency)"
		case len(h.Signals) > 0:
			state = "unhealthy: " + strings.Join(h.Signals, ", ")
		}
		fmt.Fprintf(&b, "  %s %s: %s\n", n.Kind, n.Name, state)
	}
	if len(g.Unexpanded) > 0 {
		fmt.Fprintf(&b, "Not followed further (graph bounds): %s\n", strings.Join(g.Unexpanded, ", "))
	}
	if promNote != "" {
		b.WriteString(promNote + "\n")
	}
	b.WriteString("Localization (the deepest unhealthy workload whose dependencies are healthy): ")
	switch r.Verdict {
	case VerdictSuspect:
		fmt.Fprintf(&b, "%s — path %s.", r.Suspect, strings.Join(r.Path, " → "))
		if len(r.HealthyOnPath) > 0 {
			fmt.Fprintf(&b, " %s on the path look healthy.", strings.Join(r.HealthyOnPath, ", "))
		}
		fmt.Fprintf(&b, " The alert on %s is a symptom of it.\n", target)
	case VerdictSelf:
		fmt.Fprintf(&b, "%s itself; no dependency of it is unhealthy.\n", target)
	case VerdictTie:
		fmt.Fprintf(&b, "none: %s are unhealthy and none depends on another.\n", strings.Join(r.Candidates, ", "))
	case VerdictCycle:
		fmt.Fprintf(&b, "none: %s are unhealthy and depend on each other.\n", strings.Join(r.Candidates, ", "))
	case VerdictBounded:
		fmt.Fprintf(&b, "none: %s would be, but what %s depend(s) on was not read.\n", r.Suspect, strings.Join(r.Bounded, ", "))
	case VerdictUnobserved:
		fmt.Fprintf(&b, "none: %s would be, but the health of %s is not observed.\n", r.Suspect, strings.Join(r.Unobserved, ", "))
	default:
		fmt.Fprintf(&b, "none (%s).\n", r.Verdict)
	}
	if ch != nil {
		if ch.err != nil {
			fmt.Fprintf(&b, "Recent change of %s could not be read: %v\n", r.Suspect, ch.err)
		} else if ch.text != "" {
			fmt.Fprintf(&b, "Recent change of %s:\n", r.Suspect)
			for _, l := range strings.Split(strings.TrimRight(ch.text, "\n"), "\n") {
				b.WriteString("  " + l + "\n")
			}
		}
	}
	return b.String()
}
