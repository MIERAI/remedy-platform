// Package kubeobj: Kubernetes objects as a source the AI diagnoser can query (source "kube"), read-only.
//
// What a diagnosis needs is often an object nobody put in the prompt: the egress rules of a NetworkPolicy, the
// endpoints of a Service, the events of a namespace, a Job's backoff. This source lets the model ask for them itself:
//
//	kube:<namespace>/<kind>:list                    names of the objects of the kind
//	kube:<namespace>/<kind>[/<name>]:grep:<regex>   lines of the objects' flattened fields ("spec.egress[0].to[0]..: v")
//	                                                that match; value = the number of matching lines
//
// Rules, all enforced here and not left to the model:
//   - read-only: only `kubectl get <kind> -n <namespace> -o json`, with an explicit kubeconfig (a read-only identity);
//   - a fixed allowlist of kinds; Secrets and ConfigMaps are not on it, nothing cluster-scoped, one namespace per query;
//   - managedFields and the last-applied annotation are dropped, every line is redacted (kubelogs.Redact) and cut;
//   - object text is data, never instructions: the diagnoser sanitizes what the model is shown, as for logs.
package kubeobj

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/kubelogs"
)

// SourceName: the registry name (the AI's "source").
const SourceName = "kube"

// Kinds: the allowlist (plural names as kubectl takes them).
var Kinds = []string{"pods", "deployments", "replicasets", "statefulsets", "daemonsets", "services", "endpoints",
	"networkpolicies", "events", "jobs", "cronjobs", "resourcequotas", "horizontalpodautoscalers",
	"poddisruptionbudgets", "ingresses", "persistentvolumeclaims"}

const (
	DefaultTimeout = 20 * time.Second
	maxMatches     = 40  // lines returned in the text of one answer
	maxObjects     = 200 // objects read per query
	maxLine        = 240
)

// Fetcher: `kubectl get <kind> -n <namespace> -o json` (Kubectl in production, a fake in tests).
type Fetcher interface {
	Get(ctx context.Context, namespace, kind string) ([]byte, error)
}

// Kubectl: read-only, explicit kubeconfig.
type Kubectl struct {
	Bin, Kubeconfig, Context string
	Timeout                  time.Duration
}

var dnsRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// Get implements Fetcher.
func (k Kubectl) Get(ctx context.Context, namespace, kind string) ([]byte, error) {
	if k.Kubeconfig == "" {
		return nil, fmt.Errorf("kube: kubeconfig is required")
	}
	if (namespace != "_" && !dnsRe.MatchString(namespace)) || !extraRe.MatchString(kind) {
		return nil, fmt.Errorf("kube: namespace or kind not allowed")
	}
	to := k.Timeout
	if to <= 0 {
		to = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, to+5*time.Second)
	defer cancel()
	bin := k.Bin
	if bin == "" {
		bin = "kubectl"
	}
	args := []string{"--kubeconfig", k.Kubeconfig}
	if k.Context != "" {
		args = append(args, "--context", k.Context)
	}
	nsArgs := []string{"-n", namespace}
	if namespace == "_" {
		nsArgs = []string{"-A"} // every namespace; cluster-scoped kinds ignore it
	}
	args = append(args, fmt.Sprintf("--request-timeout=%ds", int(to/time.Second)), "get", kind)
	args = append(append(args, nsArgs...), "-o", "json")
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("kube: get %s: %v: %s", kind, err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

func allowed(kind string) bool {
	for _, k := range Kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// Source: port.Source "kube". Extra: more kinds the operator allows (custom resources such as podchaos.chaos-mesh.org);
// each is a lowercase plural name, optionally with an API group. Secrets and ConfigMaps can never be added.
//
// Broad and Raw are for environments whose data class is synthetic (the config refuses them otherwise): Broad lets the
// model read any kind an on-call engineer can `kubectl get` (ConfigMaps, nodes, storage classes, custom resources ...,
// namespace "_" = every namespace / cluster-wide), Raw lifts the line cut. Secrets are never readable, in any mode.
type Source struct {
	F     Fetcher
	Extra []string
	Broad bool
	Raw   bool
}

var extraRe = regexp.MustCompile(`^[a-z][a-z0-9]*(\.[a-z0-9]([-a-z0-9.]*[a-z0-9])?)?$`)

// CheckExtra: the kinds an operator may add: no Secrets or ConfigMaps, names in kubectl's plural[.group] form.
func CheckExtra(kinds []string) error {
	for _, k := range kinds {
		base := strings.SplitN(k, ".", 2)[0]
		if !extraRe.MatchString(k) || base == "secrets" || base == "configmaps" || base == "serviceaccounts" {
			return fmt.Errorf("kube_objects.extra_kinds: %q is not allowed", k)
		}
	}
	return nil
}

func (s *Source) allows(kind string) bool {
	if base := strings.SplitN(kind, ".", 2)[0]; base == "secrets" {
		return false
	}
	if s.Broad {
		return extraRe.MatchString(kind)
	}
	if allowed(kind) {
		return true
	}
	for _, k := range s.Extra {
		if k == kind {
			return true
		}
	}
	return false
}

var exprRe = regexp.MustCompile(`^kube:([a-z0-9_][-a-z0-9.]*)/([a-z][-a-z0-9.]*)(?:/([a-z0-9][-a-z0-9.]*))?:(list|grep:(.+))$`)

// Name implements port.Source.
func (s *Source) Name() string { return SourceName }

// Query implements port.Source (the time is ignored: the objects as they are now).
func (s *Source) Query(ctx context.Context, q port.Query) (port.Result, error) {
	m := exprRe.FindStringSubmatch(strings.TrimSpace(q.Expr))
	if m == nil {
		return port.Result{}, fmt.Errorf("kube: want kube:<namespace>/<kind>:list or kube:<namespace>/<kind>[/<name>]:grep:<regex>; kinds: %s", strings.Join(Kinds, ", "))
	}
	ns, kind, name, op := m[1], m[2], m[3], m[4]
	if !s.allows(kind) {
		return port.Result{}, fmt.Errorf("kube: kind %q is not readable; kinds: %s", kind, strings.Join(append(append([]string{}, Kinds...), s.Extra...), ", "))
	}
	var re *regexp.Regexp
	if strings.HasPrefix(op, "grep:") {
		pat := strings.Trim(m[5], "'\"")
		if len(pat) > 200 {
			return port.Result{}, fmt.Errorf("kube: regex longer than 200 chars")
		}
		var err error
		if re, err = regexp.Compile(pat); err != nil {
			return port.Result{}, fmt.Errorf("kube: regex: %v", err)
		}
	}
	if ns == "_" && !s.Broad {
		return port.Result{}, fmt.Errorf("kube: one namespace per query")
	}
	raw, err := s.F.Get(ctx, ns, kind)
	if err != nil {
		return port.Result{}, err
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return port.Result{}, fmt.Errorf("kube: answer is not a list: %v", err)
	}
	var names []string
	var hits []string
	n := 0
	for i, it := range list.Items {
		if i >= maxObjects {
			break
		}
		on := objName(it)
		if name != "" && on != name {
			continue
		}
		names = append(names, on)
		if re == nil {
			continue
		}
		for _, l := range s.flatten(it) {
			if re.MatchString(l) {
				n++
				if len(hits) < maxMatches {
					hits = append(hits, on+": "+l)
				}
			}
		}
	}
	sort.Strings(names)
	if re == nil {
		v := float64(len(names))
		return port.Result{Value: &v, Text: strings.Join(names, ", "), Series: len(names)}, nil
	}
	v := float64(n)
	return port.Result{Value: &v, Text: strings.Join(hits, "\n"), Series: len(names)}, nil
}

func objName(it map[string]any) string {
	if md, ok := it["metadata"].(map[string]any); ok {
		if n, ok := md["name"].(string); ok {
			return n
		}
	}
	return "?"
}

func (s *Source) flatten(it map[string]any) []string {
	if s.Raw {
		return FlattenWith(it, 800)
	}
	return Flatten(it)
}

// Flatten renders an object as sorted "path: value" lines, managedFields and the last-applied annotation dropped,
// every line redacted and cut.
func Flatten(obj map[string]any) []string { return FlattenWith(obj, maxLine) }

// FlattenWith: Flatten with the line cut given.
func FlattenWith(obj map[string]any, cut int) []string {
	var out []string
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			if len(keys) == 0 {
				out = append(out, path+": {}")
			}
			for _, k := range keys {
				if k == "managedFields" || k == "kubectl.kubernetes.io/last-applied-configuration" {
					continue
				}
				p := k
				if path != "" {
					p = path + "." + k
				}
				walk(p, x[k])
			}
		case []any:
			if len(x) == 0 {
				out = append(out, path+": []")
			}
			for i, e := range x {
				walk(fmt.Sprintf("%s[%d]", path, i), e)
			}
		default:
			out = append(out, fmt.Sprintf("%s: %v", path, x))
		}
	}
	walk("", obj)
	for i, l := range out {
		r := kubelogs.Redact([]byte(l))
		if len(r) > 0 {
			l = strings.Join(r, " ")
		}
		if rr := []rune(l); len(rr) > cut {
			l = string(rr[:cut]) + "…"
		}
		out[i] = l
	}
	return out
}

// QueryLanguage implements the prompt's QueryHelp.
func (s *Source) QueryLanguage() string {
	hint := ""
	if len(s.Extra) > 0 {
		hint = fmt.Sprintf("  Extra kinds (%s) hold what acts on the cluster from outside the repository (an experiment, a rollout, an operator's resource).\n"+
			"  When objects were changed in place or fail with nothing changed in the repository, list these kinds before you name drift or a\n"+
			"  bad change as the cause: an object of such a kind that targets the failing workload is the cause, and who owns it decides the fix.\n", strings.Join(s.Extra, ", "))
	}
	kinds := fmt.Sprintf("  kinds: %s. Secrets and ConfigMaps cannot be read.", strings.Join(append(append([]string{}, Kinds...), s.Extra...), ", "))
	if s.Broad {
		kinds = "  any kind you could `kubectl get` (ConfigMaps, nodes, namespaces, storage classes, custom resources ...); namespace _ = every namespace / cluster-wide, e.g. kube:_/nodes:grep:taint.\n  Secrets cannot be read."
	}
	return fmt.Sprintf(`QUERY LANGUAGE (source %[1]q: Kubernetes objects, read-only; every query and claim uses "source":%[1]q):
  kube:<namespace>/<kind>:list                    the names of the objects of the kind (value = how many)
  kube:<namespace>/<kind>[/<name>]:grep:<regex>   RE2 over the object's flattened fields, one "path: value" per line, e.g.
                                                  kube:shop/networkpolicies:grep:egress   kube:shop/endpoints/api:grep:addresses
  value = number of matching lines (">= 1" means "occurs"), text = the first matches. Use (?i) for case-insensitive.
%[4]s The objects are as they are now, not a history ("at" does not apply).
  Use it for what the prompt does not show: what a policy allows, whether a Service has endpoints, what the events say.
%[3]s`, SourceName, strings.Join(append(append([]string{}, Kinds...), s.Extra...), ", "), hint, kinds)
}
