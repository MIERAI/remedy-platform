// Package peerdiff: "good vs bad peer diff" (design §6.25). When some pods of a workload are unhealthy and others
// are healthy — replicas of the same workload, the same workload in a sibling namespace, a pod unhealthy on one node
// and healthy on another — the differences between them are the suspects. It targets what the drift check cannot see:
// env values and ConfigMap / Secret contents changed live, volumes, image digests behind a tag, node-specific faults.
//
// Two parts, one package:
//
//   - Provider (a port.ContextProvider, read-only, bounded): finds the target's unhealthy pods and their healthy
//     peers, compares their effective pod spec (env values resolved from ConfigMaps and Secrets compared by hash only,
//     never printed), volumes, node, image digest, the configuration each pod read (by its start time against the
//     object's last write), ranks the differences by how cleanly they separate unhealthy from healthy, and writes
//     labels (Label*) and a document (Annotation, only when there are suspects).
//   - Conclude (a deterministic diagnosis stage): labels in → a conclusion or abstain. A decisive single difference
//     whose healthy side is what the repository declares → config_drift, resync of that object (reversible: the
//     repository's state); all unhealthy pods on one node, nothing else differing, corroborated → a node suspect,
//     report-only. Anything else: no conclusion (the document stays evidence).
//
// Prior art: Honeycomb BubbleUp (contrast a selection with its baseline, rank attributes by difference), Facebook's
// fast dimensional analysis (drop identifiers that differ on every record), Draco (statistical comparison of good and
// bad behaviour). Off (no peer_diff section) = this package is not wired: everything byte for byte as before.
package peerdiff

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Annotation: the document peer_diff (only when there are suspects).
const Annotation = "remedy.peer_diff"

// Target labels (only written by this provider: absent when it is off).
const (
	LabelResult   = "remedy_peer_diff"          // no_bad | no_peer | none | suspects | decisive
	LabelBad      = "remedy_peer_bad"           // the target's unhealthy pods
	LabelGood     = "remedy_peer_good"          // their healthy peers
	LabelFrom     = "remedy_peer_from"          // namespace | siblings ("" without peers)
	LabelSuspects = "remedy_peer_suspects"      // differences with separation ≥ 0.5
	LabelKind     = "remedy_peer_kind"          // the decisive difference: env | config | image | digest | command | resources | probe | mounts | volume | scheduling | serviceaccount | template | node
	LabelObject   = "remedy_peer_object"        // where it lives: <Kind>/<name> ("" = nowhere to act)
	LabelDeclared = "remedy_peer_declared"      // good: the repository declares the healthy side; bad: the unhealthy side; other; "" = not known
	LabelWhere    = "remedy_peer_where"         // the place (decide.Where) of the decisive difference
	LabelAction   = "remedy_peer_action"        // resync | report | "" (Conclude acts on it)
	LabelNodeWhy  = "remedy_peer_node_evidence" // node: what corroborates it ("+"-joined)
)

// Getter: read-only access to one namespace (kubestate.Kubectl satisfies it: the verb get only).
type Getter interface {
	Get(ctx context.Context, namespace string, kinds ...string) ([]byte, error)
}

// ClusterGetter: cluster-scoped get (nodes; optional).
type ClusterGetter interface {
	GetCluster(ctx context.Context, kinds ...string) ([]byte, error)
}

// Bounds.
const (
	MaxPods       = 100 // pods of the target compared
	MaxNamespaces = 3   // sibling namespaces read
	MaxLines      = 6   // suspects in the document
)

// Provider: see the package doc.
type Provider struct {
	Get Getter
	// Desired: the namespace's objects as the repository declares them (rendered); nil = the declared side is not
	// known (suspects only, never a resync).
	Desired func(ctx context.Context, s contract.Symptom) ([]map[string]any, error)
	// Namespaces: sibling namespaces (lanes, environments) that run the same workloads, read for healthy peers only
	// when the target's own namespace has none. Empty = the own namespace only.
	Namespaces []string
	Now        func() time.Time
}

var dnsRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// ValidNamespace: a namespace name Provider.Namespaces accepts.
func ValidNamespace(ns string) bool { return dnsRe.MatchString(ns) }

func (p *Provider) read(ctx context.Context, ns string) (*nsState, error) {
	objs, err := p.Get.Get(ctx, ns, "pods", "replicasets", "configmaps")
	if err != nil {
		return nil, err
	}
	secrets, err := p.Get.Get(ctx, ns, "secrets")
	if err != nil {
		secrets = nil // RBAC may forbid Secrets: their values are then not compared
	}
	events, err := p.Get.Get(ctx, ns, "events")
	if err != nil {
		events = nil
	}
	return parseNamespace(ns, objs, secrets, events)
}

// Enrich implements port.ContextProvider.
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	ns, name := s.Target.Namespace, s.Target.Name
	if s.Target.Kind != "k8s-workload" || !dnsRe.MatchString(ns) || !dnsRe.MatchString(name) {
		return nil
	}
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	since := now.Add(-15 * time.Minute)
	if !s.StartsAt.IsZero() {
		since = s.StartsAt.Add(-10 * time.Minute)
	}
	st, err := p.read(ctx, ns)
	if err != nil {
		return fmt.Errorf("peerdiff: %w", err)
	}
	workload, bad, goodPods, all := targetPods(st, name, now, since)
	labels := map[string]string{LabelBad: strconv.Itoa(len(bad)), LabelGood: "0"}
	var a Analysis
	switch {
	case workload == "":
		labels[LabelResult] = "no_bad"
		labels[LabelBad] = "0"
	case len(bad) == 0:
		labels[LabelResult] = "no_bad"
	default:
		from := "namespace"
		if len(goodPods) == 0 {
			from = "siblings"
			for i, sib := range p.Namespaces {
				if i >= MaxNamespaces || sib == ns || !dnsRe.MatchString(sib) {
					continue
				}
				sst, err := p.read(ctx, sib)
				if err != nil {
					continue
				}
				_, _, g, _ := targetPods(sst, name, now, since)
				goodPods = append(goodPods, g...)
			}
		}
		labels[LabelGood] = strconv.Itoa(len(goodPods))
		if len(goodPods) == 0 {
			labels[LabelResult] = "no_peer"
			break
		}
		labels[LabelFrom] = from
		var declared map[string]feature
		var declaredObjects map[string]object
		if p.Desired != nil {
			if d, err := p.Desired(ctx, *s); err == nil {
				if ds := parseDesired(d); ds != nil {
					if t, ok := ds.templates[workload]; ok {
						declared = specFeatures(t)
					}
					declaredObjects = ds.objects
				}
			}
		}
		a = analyze(workload, bad, goodPods, declared, declaredObjects)
		a.PeersFrom = from
		if a.Decisive != nil && a.Decisive.Class == classPlacement {
			p.corroborateNode(ctx, &a, all)
		}
		labels[LabelSuspects] = strconv.Itoa(len(a.Suspects))
		switch {
		case a.Decisive != nil:
			labels[LabelResult] = "decisive"
			d := a.Decisive
			labels[LabelKind] = kindOf(*d)
			labels[LabelObject] = d.Object
			labels[LabelDeclared] = d.Declared
			labels[LabelWhere] = whereOf(*d, bad)
			labels[LabelAction] = actionOf(*d, declared != nil || declaredObjects != nil)
			if d.Class == classPlacement {
				labels[LabelNodeWhy] = strings.Join(a.NodeEvidence, "+")
			}
		case len(a.Suspects) > 0:
			labels[LabelResult] = "suspects"
		default:
			labels[LabelResult] = "none"
		}
	}
	nl := make(map[string]string, len(s.Target.Labels)+len(labels))
	for k, v := range s.Target.Labels {
		nl[k] = v
	}
	for k, v := range labels {
		nl[k] = v
	}
	s.Target.Labels = nl
	ann := make(map[string]string, len(s.Annotations)+1)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	delete(ann, Annotation)
	if len(a.Suspects) > 0 {
		ann[Annotation] = a.Text()
	}
	s.Annotations = ann
	return nil
}

// targetPods: the target's workload (<Kind>/<name>), its unhealthy and healthy pods, and every pod's view of the
// namespace (for the node check).
func targetPods(st *nsState, name string, now, since time.Time) (string, []podView, []podView, []podView) {
	workload := ""
	var bad, goodPods, all []podView
	n := 0
	for _, p := range st.Pods {
		if p.Metadata.DeletionTimestamp != nil || p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed" {
			continue
		}
		k, w := st.workloadOf(p)
		v := st.view(p, now, since)
		all = append(all, v)
		if w != name || n >= MaxPods {
			continue
		}
		n++
		workload = k + "/" + w
		switch {
		case v.Bad:
			bad = append(bad, v)
		case good(v):
			goodPods = append(goodPods, v)
		}
	}
	return workload, bad, goodPods, all
}

// corroborateNode: all unhealthy pods on one node, nothing else differing, is decisive only with more than the one
// split (two pods on two nodes differ in their node by construction): several unhealthy pods of the target on it,
// another workload unhealthy on it and healthy elsewhere, or the node itself reporting a condition / taint.
func (p *Provider) corroborateNode(ctx context.Context, a *Analysis, all []podView) {
	node := strings.TrimPrefix(a.Decisive.Object, "Node/")
	for _, b := range a.BadPods {
		if b.Node != node {
			a.Decisive, a.DecisiveWhy = nil, "many" // not all on one node
			return
		}
	}
	var ev []string
	if len(a.BadPods) >= 2 {
		ev = append(ev, "several_target_pods")
	}
	badOther, goodElsewhere := false, false
	target := map[string]bool{}
	for _, v := range append(append([]podView(nil), a.BadPods...), a.GoodPods...) {
		target[v.Namespace+"/"+v.Name] = true
	}
	for _, v := range all {
		if target[v.Namespace+"/"+v.Name] {
			continue
		}
		if v.Node == node && v.Bad {
			badOther = true
		}
		if v.Node != node && good(v) {
			goodElsewhere = true
		}
	}
	if badOther && goodElsewhere {
		ev = append(ev, "other_workloads")
	}
	if cg, ok := p.Get.(ClusterGetter); ok {
		if raw, err := cg.GetCluster(ctx, "nodes"); err == nil {
			ev = append(ev, nodeConditions(raw, node)...)
		}
	}
	a.NodeEvidence = ev
	if len(ev) == 0 {
		a.Decisive, a.DecisiveWhy = nil, "node_uncorroborated"
	}
}

// nodeConditions: what the node itself reports (NotReady, a pressure condition, a NoSchedule / NoExecute taint not
// added by the cluster for a not-ready node, cordoned).
func nodeConditions(raw []byte, node string) []string {
	var nl list[struct {
		Metadata meta `json:"metadata"`
		Spec     struct {
			Unschedulable bool `json:"unschedulable"`
			Taints        []struct {
				Key    string `json:"key"`
				Effect string `json:"effect"`
			} `json:"taints"`
		} `json:"spec"`
		Status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	}]
	if json.Unmarshal(raw, &nl) != nil {
		return nil
	}
	var out []string
	for _, n := range nl.Items {
		if n.Metadata.Name != node {
			continue
		}
		for _, c := range n.Status.Conditions {
			switch {
			case c.Type == "Ready" && c.Status != "True":
				out = append(out, "node_not_ready")
			case c.Type != "Ready" && c.Status == "True" && reasonRe.MatchString(c.Type):
				out = append(out, "node_"+strings.ToLower(c.Type))
			}
		}
		if n.Spec.Unschedulable {
			out = append(out, "node_cordoned")
		}
		for _, t := range n.Spec.Taints {
			if (t.Effect == "NoSchedule" || t.Effect == "NoExecute") && !strings.HasPrefix(t.Key, "node.kubernetes.io/") &&
				!strings.HasPrefix(t.Key, "node-role.kubernetes.io/") {
				out = append(out, "node_taint")
				break
			}
		}
	}
	return out
}

// kindOf: the label value for a difference.
func kindOf(s Suspect) string {
	switch {
	case s.Key == "node":
		return "node"
	case s.Key == "revision":
		return "template"
	case strings.HasPrefix(s.Key, "value/"), strings.HasPrefix(s.Key, "content/"):
		return "config"
	}
	k, _, _ := strings.Cut(s.Key, "/")
	return k
}

// whereOf: the place (decide.Where) of a decisive difference. Configuration the process cannot start with is
// startup_config; one it runs with and misbehaves, runtime_config.
func whereOf(s Suspect, bad []podView) string {
	startup := true
	for _, b := range bad {
		if b.Why == "not_ready" {
			startup = false
		}
	}
	cfg := "runtime_config"
	if startup {
		cfg = "startup_config"
	}
	switch kindOf(s) {
	case "env", "envfrom", "config", "command", "mounts", "volume", "serviceaccount", "template":
		return cfg
	case "image", "digest":
		return "image"
	case "resources":
		return "resources"
	case "probe":
		return "probe"
	case "scheduling":
		return "scheduling"
	case "node":
		return "node_component"
	}
	return ""
}

// actionOf: resync when the repository declares the healthy side and the object is one a resync can put back;
// report for a node; "" otherwise (evidence only).
func actionOf(s Suspect, haveDesired bool) string {
	if s.Class == classPlacement {
		return "report"
	}
	if !haveDesired || s.Declared != "good" || s.Object == "" {
		return ""
	}
	k, _, _ := strings.Cut(s.Object, "/")
	switch k {
	case "Deployment", "StatefulSet", "DaemonSet", "ConfigMap", "Secret":
		return "resync"
	}
	return ""
}

// Text: the document. Values of env, commands and ConfigMap / Secret contents are never printed (nor their hashes).
func (a Analysis) Text() string {
	var b strings.Builder
	why := map[string]int{}
	for _, p := range a.BadPods {
		why[p.Why]++
	}
	var ws []string
	for k, n := range why {
		ws = append(ws, fmt.Sprintf("%s %d", k, n))
	}
	sort.Strings(ws)
	from := "same namespace"
	if a.PeersFrom == "siblings" {
		from = "sibling namespaces"
	}
	fmt.Fprintf(&b, "Peer diff: %s: %d unhealthy pod(s) (%s) vs %d healthy peer(s) (%s).\n", a.Workload, len(a.BadPods),
		strings.Join(ws, ", "), len(a.GoodPods), from)
	b.WriteString("Differences, ranked by how cleanly they separate unhealthy from healthy pods:\n")
	for i, s := range a.Suspects {
		if i >= MaxLines {
			fmt.Fprintf(&b, "  +%d more\n", len(a.Suspects)-MaxLines)
			break
		}
		fmt.Fprintf(&b, "  %d. %s\n", i+1, s.describe())
	}
	ev := map[string]int{}
	for _, p := range a.BadPods {
		for r, n := range p.Events {
			ev[r] += n
		}
	}
	if len(ev) > 0 {
		var es []string
		for r, n := range ev {
			es = append(es, fmt.Sprintf("%s x%d", r, n))
		}
		sort.Strings(es)
		b.WriteString("Unhealthy pods' warning events: " + strings.Join(es, ", ") + "\n")
	}
	b.WriteString("Not counted (differ between any two pods): pod name, start time; the template revision when a compared template field explains it.\n")
	switch {
	case a.Decisive != nil && a.Decisive.Class == classPlacement:
		fmt.Fprintf(&b, "Decisive: nothing but the node differs; %s (corroborated: %s).\n", a.Decisive.Object, strings.Join(a.NodeEvidence, ", "))
	case a.Decisive != nil:
		fmt.Fprintf(&b, "Decisive: one difference, in %s.\n", nonEmpty(a.Decisive.Object, "no object the platform can act on"))
	case a.DecisiveWhy == "many":
		b.WriteString("No single decisive difference (several objects differ): evidence only.\n")
	case a.DecisiveWhy == "node_uncorroborated":
		b.WriteString("Only the node differs, with nothing corroborating it (two pods on two nodes always differ there): evidence only.\n")
	}
	b.WriteString("Read: a difference that separates cleanly and that someone changed (env, configuration, image) is the first suspect; " +
		"the node is one only when nothing else differs.\n")
	return b.String()
}

func nonEmpty(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
