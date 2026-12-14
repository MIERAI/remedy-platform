// Package upstream: a port.ContextProvider that gives the diagnoser and the decision the change facts of the
// workloads the symptom's target depends on (fixes_2026_12_14.upstream_facts, default off; 2026-12-14).
//
// The recent-change context (recentchange, workloadspec) looks at the target only. When the culprit is a workload the
// target calls — a commit moved the database to another node, changed its data directory — and that workload raised no
// alert of its own within the window, only the caller's SLO alerts fire: the target's facts say "no commit changed this
// workload", the model never sees the upstream commit, and the decision cuts a gitops_change origin to unknown.
//
// Dependencies come from the repository (the rendered environment of the target, read-only): a Service the target's
// pod template names as a host — in an env value, args, command, or a value of a ConfigMap / Secret it references
// (env valueFrom / envFrom; read in memory to find host names only: no value ever leaves this package, only the
// Service, the variable and the object's name) — and the workload that Service selects. Up to MaxDepth hops (default
// 2: the caller's dependency and its dependencies), at most Max workloads (default 3), nearest first.
//
// For each: the repository commit (workloadspec.RepoFacts) and the rollout after it (recentchange.Find /
// GitopsFact, with the target's recent-change settings), the same finding the target gets for itself. Output:
//
//   - text appended to the recent-change document (contract.AnnotationRecentChange) for the model;
//   - LabelChecked (the workloads looked at, "none") and LabelChange (those whose repository finding is "1": a commit
//     changed it and its rollout followed before the symptom, "none"), LabelPaths (the commit's field paths when
//     exactly one): decide reads LabelChange (axisrules.Facts.Upstream).
//
// Nothing is written without the switch: the provider is not built.
package upstream

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/recentchange"
	"github.com/MIERAI/remedy-platform/internal/context/workloadspec"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/gitops"
)

// Labels (only with fixes_2026_12_14.upstream_facts).
const (
	LabelChecked = "remedy_change_upstream_checked" // upstream workloads looked at, "+"-joined ("none")
	LabelChange  = "remedy_change_upstream"         // of them: a repository commit and its rollout before the symptom ("none")
	LabelPaths   = "remedy_change_upstream_paths"   // that commit's field paths, when exactly one ("" otherwise / unknown)
)

// Defaults.
const (
	DefaultMax      = 3
	DefaultMaxDepth = 2
)

// Provider: see the package doc.
type Provider struct {
	Forge   workloadspec.Checkouter
	Changes *recentchange.Provider // the target's recent-change provider (source, lookback, sync window, facts_only)
	// Render: the environment's rendered objects of a target (default gitops.RenderAll); RepoFacts: the newest
	// repository commit of a workload (default workloadspec.RepoFacts). Tests.
	Render    func(dir, namespace, name string) ([]map[string]any, error)
	RepoFacts func(dir, namespace, name string, startsAt time.Time) map[string]string
	Max       int
	MaxDepth  int
}

var dnsRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// Enrich implements port.ContextProvider. Targets without a repository or a start time are left alone; a checkout
// or render error is returned (the orchestrator logs it and goes on).
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	t := s.Target
	if t.Kind != "k8s-workload" || t.Repo == "" || !dnsRe.MatchString(t.Namespace) || !dnsRe.MatchString(t.Name) || s.StartsAt.IsZero() {
		return nil
	}
	dir, err := p.Forge.Checkout(ctx, t.Repo)
	if err != nil {
		return fmt.Errorf("upstream: checkout %s: %w", t.Repo, err)
	}
	defer os.RemoveAll(dir)
	render := p.Render
	if render == nil {
		render = gitops.RenderAll
	}
	objs, err := render(dir, t.Namespace, t.Name)
	if err != nil {
		return fmt.Errorf("upstream: render: %w", err)
	}
	deps := Dependencies(objs, t.Namespace, t.Name, or(p.MaxDepth, DefaultMaxDepth), or(p.Max, DefaultMax))
	repoFacts := p.RepoFacts
	if repoFacts == nil {
		repoFacts = workloadspec.RepoFacts
	}
	lookback, sync := p.Changes.Lookback, p.Changes.SyncWindow
	if lookback <= 0 {
		lookback = recentchange.DefaultLookback
	}
	if sync <= 0 {
		sync = recentchange.DefaultSyncWindow
	}
	var b strings.Builder
	var checked, changed []string
	var paths string
	for _, d := range deps {
		checked = append(checked, d.Workload)
		c, err := p.Changes.Find(ctx, t.Namespace, d.Workload, s.StartsAt)
		if err != nil {
			fmt.Fprintf(&b, "Upstream %s (%s): its recent change could not be read: %v\n", d.Workload, d.Via, err)
			continue
		}
		fmt.Fprintf(&b, "Upstream %s — the target depends on it (%s):\n", d.Workload, d.Via)
		b.WriteString(indent(c.Text(t.Namespace, d.Workload, s.StartsAt, lookback)))
		labels := repoFacts(dir, t.Namespace, d.Workload, s.StartsAt)
		gf := recentchange.GitopsFact
		if p.Changes.FactsOnly {
			gf = recentchange.GitopsFactsOnly
		}
		fact, line := gf(labels, c, lookback, sync)
		if line != "" {
			b.WriteString(indent(line))
		}
		if fact == "1" {
			changed = append(changed, d.Workload)
			paths = labels[contract.LabelRepoCommitPaths]
		}
	}
	labels := make(map[string]string, len(s.Target.Labels)+3)
	for k, v := range s.Target.Labels {
		labels[k] = v
	}
	labels[LabelChecked], labels[LabelChange], labels[LabelPaths] = orNone(checked), orNone(changed), ""
	if len(changed) == 1 {
		labels[LabelPaths] = paths
	}
	s.Target.Labels = labels
	if len(deps) == 0 {
		return nil
	}
	ann := make(map[string]string, len(s.Annotations)+1)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	text := ann[contract.AnnotationRecentChange]
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	ann[contract.AnnotationRecentChange] = text + "Workloads the target depends on (from the repository: a Service its configuration names as a host), " +
		"each with the same recent-change record; a fault that came in with a commit to one of them shows in the caller's symptoms first:\n" + b.String()
	s.Annotations = ann
	return nil
}

func indent(s string) string {
	var out []string
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		out = append(out, "  "+l)
	}
	return strings.Join(out, "\n") + "\n"
}

func or(v, d int) int {
	if v > 0 {
		return v
	}
	return d
}

func orNone(xs []string) string {
	if len(xs) == 0 {
		return "none"
	}
	return strings.Join(xs, "+")
}

// Dep: one upstream workload and how the target (or the workload before it) reaches it.
type Dep struct {
	Workload string
	Via      string // "env DATABASE_URL (Secret db key uri) → Service postgres"
	Depth    int
}

// Dependencies: the workloads the target reaches through Services its configuration names (breadth first, at most
// maxDepth hops and max workloads; the target itself never).
func Dependencies(objs []map[string]any, namespace, target string, maxDepth, max int) []Dep {
	idx := index(objs)
	seen := map[string]bool{target: true}
	var out []Dep
	frontier := []string{target}
	for depth := 1; depth <= maxDepth && len(frontier) > 0 && len(out) < max; depth++ {
		var next []string
		for _, from := range frontier {
			w := idx.workloads[from]
			if w == nil {
				continue
			}
			for _, h := range idx.hosts(w, namespace) {
				up := idx.selected(h.service)
				if up == "" || seen[up] || len(out) >= max {
					continue
				}
				seen[up] = true
				via := h.via + " → Service " + h.service
				if depth > 1 {
					via = "via " + from + ": " + via
				}
				out = append(out, Dep{Workload: up, Via: via, Depth: depth})
				next = append(next, up)
			}
		}
		frontier = next
	}
	return out
}

type objIndex struct {
	workloads map[string]map[string]any // Deployment / StatefulSet / DaemonSet by name
	services  map[string]map[string]any
	config    map[string]map[string]string // "ConfigMap/<name>" / "Secret/<name>" → key → value (in memory only)
	order     []string                     // workload names, sorted
}

func index(objs []map[string]any) objIndex {
	x := objIndex{workloads: map[string]map[string]any{}, services: map[string]map[string]any{}, config: map[string]map[string]string{}}
	for _, o := range objs {
		kind, _ := o["kind"].(string)
		md, _ := o["metadata"].(map[string]any)
		name, _ := md["name"].(string)
		if name == "" {
			continue
		}
		switch kind {
		case "Deployment", "StatefulSet", "DaemonSet":
			x.workloads[name] = o
			x.order = append(x.order, name)
		case "Service":
			x.services[name] = o
		case "ConfigMap":
			x.config["ConfigMap/"+name] = strMap(o["data"], false)
		case "Secret":
			m := strMap(o["data"], true)
			for k, v := range strMap(o["stringData"], false) {
				m[k] = v
			}
			x.config["Secret/"+name] = m
		}
	}
	sort.Strings(x.order)
	return x
}

func strMap(v any, b64 bool) map[string]string {
	out := map[string]string{}
	m, _ := v.(map[string]any)
	for k, x := range m {
		s, ok := x.(string)
		if !ok {
			continue
		}
		if b64 {
			d, err := base64.StdEncoding.DecodeString(s)
			if err != nil {
				continue
			}
			s = string(d)
		}
		out[k] = s
	}
	return out
}

// selected: the workload the Service selects (its selector ⊆ the pod template's labels; the first by name).
func (x objIndex) selected(service string) string {
	svc := x.services[service]
	spec, _ := svc["spec"].(map[string]any)
	sel, _ := spec["selector"].(map[string]any)
	if len(sel) == 0 {
		return ""
	}
	for _, name := range x.order {
		ws, _ := x.workloads[name]["spec"].(map[string]any)
		tpl, _ := ws["template"].(map[string]any)
		md, _ := tpl["metadata"].(map[string]any)
		labels, _ := md["labels"].(map[string]any)
		match := true
		for k, v := range sel {
			if labels[k] != v {
				match = false
				break
			}
		}
		if match {
			return name
		}
	}
	return ""
}

type hostRef struct{ service, via string }

// hosts: the Services a workload's pod template names, with where (first mention per Service, in template order).
func (x objIndex) hosts(w map[string]any, namespace string) []hostRef {
	spec, _ := w["spec"].(map[string]any)
	tpl, _ := spec["template"].(map[string]any)
	ps, _ := tpl["spec"].(map[string]any)
	var out []hostRef
	seen := map[string]bool{}
	add := func(value, key, via string) {
		for _, h := range hostNames(value, key) {
			svc := x.serviceOf(h, namespace)
			if svc == "" || seen[svc] {
				continue
			}
			seen[svc] = true
			out = append(out, hostRef{svc, via})
		}
	}
	for _, ck := range []string{"initContainers", "containers"} {
		cs, _ := ps[ck].([]any)
		for _, c := range cs {
			cm, _ := c.(map[string]any)
			for _, e := range anyList(cm["env"]) {
				name, _ := e["name"].(string)
				if v, ok := e["value"].(string); ok {
					add(v, name, "env "+name)
				}
				vf, _ := e["valueFrom"].(map[string]any)
				for kind, ref := range map[string]string{"ConfigMap": "configMapKeyRef", "Secret": "secretKeyRef"} {
					r, _ := vf[ref].(map[string]any)
					on, _ := r["name"].(string)
					key, _ := r["key"].(string)
					if v, ok := x.config[kind+"/"+on][key]; ok {
						add(v, name+" "+key, fmt.Sprintf("env %s (%s %s key %s)", name, kind, on, key))
					}
				}
			}
			for _, e := range anyList(cm["envFrom"]) {
				for kind, ref := range map[string]string{"ConfigMap": "configMapRef", "Secret": "secretRef"} {
					r, _ := e[ref].(map[string]any)
					on, _ := r["name"].(string)
					data := x.config[kind+"/"+on]
					keys := make([]string, 0, len(data))
					for k := range data {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					for _, k := range keys {
						add(data[k], k, fmt.Sprintf("envFrom %s %s key %s", kind, on, k))
					}
				}
			}
			for _, f := range []string{"command", "args"} {
				for _, a := range anyStrings(cm[f]) {
					add(a, "", f)
				}
			}
		}
	}
	return out
}

func anyList(v any) []map[string]any {
	xs, _ := v.([]any)
	var out []map[string]any
	for _, x := range xs {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func anyStrings(v any) []string {
	xs, _ := v.([]any)
	var out []string
	for _, x := range xs {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// serviceOf: the Service of the namespace a host name means ("postgres", "postgres.<ns>", "postgres.<ns>.svc…").
func (x objIndex) serviceOf(host, namespace string) string {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	name, rest, _ := strings.Cut(host, ".")
	if _, ok := x.services[name]; !ok {
		return ""
	}
	if rest == "" || rest == namespace || rest == namespace+".svc" || strings.HasPrefix(rest, namespace+".svc.") {
		return name
	}
	return ""
}

var (
	urlRe   = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s,;"'<>]+`)
	splitRe = regexp.MustCompile(`[\s,;"'=()\[\]]+`)
	hostRe  = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9.]*[A-Za-z0-9])?$`)
	// hostKeyRe: a variable / key whose value is an address, so a bare word there is a host name ("PGHOST=db")
	hostKeyRe = regexp.MustCompile(`(?i)host|addr|url|uri|endpoint|server|dsn|service|svc|upstream|backend`)
)

// hostNames: the host names a value mentions — URLs (scheme://[user[:pw]@]host[:port]…), host:port, user@host, and a
// bare word only when the key names an address. The value itself is never returned or kept.
func hostNames(value, key string) []string {
	var out []string
	for _, u := range urlRe.FindAllString(value, -1) {
		if pu, err := url.Parse(u); err == nil && pu.Hostname() != "" {
			out = append(out, pu.Hostname())
		}
	}
	rest := urlRe.ReplaceAllString(value, " ")
	for _, tok := range splitRe.Split(rest, -1) {
		if tok == "" {
			continue
		}
		if i := strings.LastIndex(tok, "@"); i >= 0 {
			tok = tok[i+1:]
		}
		addr := strings.ContainsAny(tok, ":/")
		if i := strings.IndexAny(tok, ":/"); i >= 0 {
			tok = tok[:i]
		}
		if !hostRe.MatchString(tok) {
			continue
		}
		if addr || strings.Contains(tok, ".") || (key != "" && hostKeyRe.MatchString(key)) {
			out = append(out, tok)
		}
	}
	return out
}
