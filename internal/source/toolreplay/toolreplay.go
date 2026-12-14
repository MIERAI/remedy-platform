// Package toolreplay: a read-only port.Source over the recorded tool outputs of one incident snapshot, in the layout
// of the public Cloud-OpsBench benchmark (one directory per case):
//
//	tool_cache.json      {"<Tool>:<json args>": <recorded output>, ...}
//	raw_data/logs.json   {"<service>": [lines], "<service>.previous": [...], "<service>.istio-proxy": [...]}
//	code/<service>/...   source files listed by the recorded ListCodeFiles output
//
// Nothing else of the case directory is read: the case's metadata (the answer) and any annotation stay out of reach.
// The source never executes anything; every answer is a recorded output (or the replay's fixed "not recorded" text,
// worded like the benchmark's own replay so a model sees what the benchmark's agents see).
//
// Query language (Expr of port.Query):
//
//	<Tool> [<json args>] [| grep <RE2>]
//
// e.g. `DescribeResource {"resource_type":"pods","name":"web-1","namespace":"shop"} | grep (?i)failed`. Without grep:
// Text = the output (truncated to MaxText runes); with grep: Text = the matching lines, Value = their number (0 when
// nothing matches, so "== 0" claims absence). Argument order does not matter; resource type aliases (po, svc, deploy …)
// are accepted.
package toolreplay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// SourceName is the registry name of this source.
const SourceName = "tools"

// MaxText: default cap on the text of one result (runes).
const MaxText = 3500

const maxRegexLen = 200

// Source: one loaded case.
type Source struct {
	dir       string
	namespace string                     // the application namespace (default for tools that need one)
	cache     map[string]json.RawMessage // canonical key → recorded output
	logs      map[string]json.RawMessage
	// MaxText: cap on result text (0 = MaxText).
	MaxText int
	// Calls: every expression answered, in order (for process metrics; not shown to the model).
	Calls []string
	// CodePath: false = off (answers and QueryLanguage exactly as before). On: GetSourceCode numbers the lines of a
	// file and pages a long one ("start_line"), GetSourceCode without file_path searches every listed file of the
	// service ("<path>:<line>: <text>"), and QueryLanguage adds a section on telling code defects from resource
	// problems (generic knowledge; nothing case-specific). The information is the same as reading each listed file
	// whole, which the benchmark's own tool returns; only our text cap made long files unreadable past their head.
	CodePath bool
}

// Load reads tool_cache.json and raw_data/logs.json of one case directory. namespace is the application namespace.
func Load(dir, namespace string) (*Source, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "tool_cache.json"))
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("toolreplay: tool_cache.json: %w", err)
	}
	s := &Source{dir: dir, namespace: namespace, cache: map[string]json.RawMessage{}}
	// Cluster-scoped entries may be recorded with or without a namespace; the first one without wins.
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		tool, args, ok := strings.Cut(k, ":")
		if !ok {
			continue // collection_timestamp and the like
		}
		var a map[string]any
		if strings.TrimSpace(args) == "" {
			a = map[string]any{}
		} else if err := json.Unmarshal([]byte(args), &a); err != nil {
			continue
		}
		ck, err := canonical(tool, a)
		if err != nil {
			continue
		}
		if _, dup := s.cache[ck]; dup && hasNamespace(a) {
			continue
		}
		s.cache[ck] = m[k]
	}
	if lb, err := os.ReadFile(filepath.Join(dir, "raw_data", "logs.json")); err == nil {
		_ = json.Unmarshal(lb, &s.logs)
	}
	return s, nil
}

func hasNamespace(a map[string]any) bool { v, ok := a["namespace"]; return ok && v != "" && v != nil }

// Name implements port.Source.
func (s *Source) Name() string { return SourceName }

// Query implements port.Source.
func (s *Source) Query(ctx context.Context, q port.Query) (port.Result, error) {
	if err := ctx.Err(); err != nil {
		return port.Result{}, err
	}
	return s.Eval(q.Expr)
}

var resourceAliases = map[string]string{
	"pod": "pods", "pods": "pods", "po": "pods",
	"service": "services", "services": "services", "svc": "services",
	"deployment": "deployments", "deployments": "deployments", "deploy": "deployments",
	"statefulset": "statefulsets", "statefulsets": "statefulsets", "sts": "statefulsets",
	"daemonset": "daemonsets", "daemonsets": "daemonsets", "ds": "daemonsets",
	"configmap": "configmaps", "configmaps": "configmaps", "cm": "configmaps",
	"secret": "secrets", "secrets": "secrets",
	"persistentvolumeclaim": "persistentvolumeclaims", "persistentvolumeclaims": "persistentvolumeclaims", "pvc": "persistentvolumeclaims",
	"replicaset": "replicasets", "replicasets": "replicasets", "rs": "replicasets",
	"ingress": "ingresses", "ingresses": "ingresses", "ing": "ingresses",
	"networkpolicy": "networkpolicies", "networkpolicies": "networkpolicies", "netpol": "networkpolicies",
	"serviceaccount": "serviceaccounts", "serviceaccounts": "serviceaccounts", "sa": "serviceaccounts",
	"job": "jobs", "jobs": "jobs",
	"endpoint": "endpoints", "endpoints": "endpoints", "ep": "endpoints",
	"persistentvolume": "persistentvolumes", "persistentvolumes": "persistentvolumes", "pv": "persistentvolumes",
	"namespace": "namespaces", "namespaces": "namespaces", "ns": "namespaces",
	"node": "nodes", "nodes": "nodes", "no": "nodes",
	"storageclass": "storageclasses", "storageclasses": "storageclasses", "sc": "storageclasses",
	"event": "events", "events": "events",
	"resourcequota": "resourcequota", "resourcequotas": "resourcequota", "quota": "resourcequota",
}

var clusterScoped = map[string]bool{"nodes": true, "persistentvolumes": true, "storageclasses": true, "namespaces": true}

// canonical: the lookup key of a tool call — tool name + its arguments normalized (resource type aliases, empty name,
// false flags dropped, legacy "output":"yaml" = output_yaml, no namespace for cluster-scoped kinds), keys sorted.
func canonical(tool string, a map[string]any) (string, error) {
	n := map[string]any{}
	for k, v := range a {
		switch x := v.(type) {
		case nil:
			continue
		case bool:
			if !x {
				continue
			}
		case float64:
			if x == float64(int64(x)) {
				v = int64(x)
			}
		case string:
			v = strings.TrimSpace(x)
		}
		n[k] = v
	}
	switch tool {
	case "GetResources", "DescribeResource":
		rt, _ := n["resource_type"].(string)
		norm, ok := resourceAliases[strings.ToLower(rt)]
		if !ok {
			return "", fmt.Errorf("unknown resource_type %q", rt)
		}
		n["resource_type"] = norm
		if _, ok := n["name"]; !ok {
			n["name"] = ""
		}
		if n["output"] == "yaml" {
			delete(n, "output")
			n["output_yaml"] = true
		}
		if clusterScoped[norm] {
			delete(n, "namespace")
		}
		if s, ok := n["label_selector"].(string); ok && s == "" {
			delete(n, "label_selector")
		}
	case "CheckServiceConnectivity":
		if p, ok := n["port"].(string); ok {
			if i, err := strconv.Atoi(p); err == nil {
				n["port"] = int64(i)
			}
		}
	}
	b, err := json.Marshal(n) // map keys are sorted
	if err != nil {
		return "", err
	}
	return tool + ":" + string(b), nil
}

// parse splits "<Tool> [<json>] [| grep <re>]".
func parse(expr string) (tool string, args map[string]any, grep string, err error) {
	e := strings.TrimSpace(expr)
	i := strings.IndexAny(e, " {|")
	if i < 0 {
		i = len(e)
	}
	tool, rest := e[:i], strings.TrimSpace(e[i:])
	if tool == "" {
		return "", nil, "", errors.New("want <Tool> [<json args>] [| grep <regex>]")
	}
	args = map[string]any{}
	if strings.HasPrefix(rest, "{") {
		dec := json.NewDecoder(strings.NewReader(rest))
		if err := dec.Decode(&args); err != nil {
			return "", nil, "", fmt.Errorf("arguments of %s are not a JSON object: %v", tool, err)
		}
		rest = strings.TrimSpace(rest[dec.InputOffset():])
	}
	if rest != "" {
		g, ok := strings.CutPrefix(rest, "|")
		g = strings.TrimSpace(g)
		g, ok2 := strings.CutPrefix(g, "grep")
		if !ok || !ok2 {
			return "", nil, "", fmt.Errorf("unexpected %q after the arguments (only \"| grep <regex>\" may follow)", rest)
		}
		grep = strings.TrimSpace(g)
		if grep == "" {
			return "", nil, "", errors.New("empty grep pattern")
		}
	}
	return tool, args, grep, nil
}

// Eval answers one expression.
func (s *Source) Eval(expr string) (_ port.Result, err error) {
	tool, args, grep, err := parse(expr)
	if err != nil {
		return port.Result{}, fmt.Errorf("tools: %w", err)
	}
	var re, reWS *regexp.Regexp
	if grep != "" {
		if len(grep) > maxRegexLen {
			return port.Result{}, fmt.Errorf("tools: grep pattern longer than %d", maxRegexLen)
		}
		grep = unquote(grep)
		if re, err = regexp.Compile(grep); err != nil {
			return port.Result{}, fmt.Errorf("tools: grep: %v", err)
		}
		if ws := collapseWS(grep); ws != grep {
			reWS, _ = regexp.Compile(ws)
		}
	}
	var out string
	if s.CodePath && tool == "GetSourceCode" {
		out, err = s.codeView(args, re == nil)
	} else {
		out, err = s.call(tool, args)
	}
	if err != nil {
		return port.Result{}, fmt.Errorf("tools: %s: %w", tool, err)
	}
	s.Calls = append(s.Calls, strings.TrimSpace(expr))
	max := s.MaxText
	if max == 0 {
		max = MaxText
	}
	if re == nil {
		return port.Result{Text: clip(out, max)}, nil
	}
	hit := grepLines(out, re, reWS)
	v := float64(len(hit))
	text := strings.Join(hit, "\n")
	if len(hit) == 0 {
		text = "(no matching lines)"
	}
	return port.Result{Value: &v, Series: len(hit), Text: clip(text, max)}, nil
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + fmt.Sprintf("\n…[truncated: %d of %d chars shown; narrow it with | grep <regex>]", n, len(r))
}

// grep semantics (what a reader of the output means, not the layout of the text):
//   - a pattern wrapped in one pair of quotes ("..." or '...', a shell habit) is the pattern inside them;
//   - the amount of blank space does not matter: a line also matches when the pattern and the line, each with runs
//     of spaces / tabs shrunk to one space, match ("cpu: 5" finds "cpu:     5");
//   - a "nothing found" answer (one line "No ... found ...", which kubectl writes to stderr) has no lines that name
//     what was looked for: it matches only a pattern for the answer itself ("No resources found"), not one for the
//     words in it ("error" in "No error logs found");
//   - JSON output: when no line matches, each record (an object without nested objects) is matched as one line, so
//     a pattern can join two fields of one record (an alert's name and its evidence).
var (
	reBlank   = regexp.MustCompile(`[ \t]+`)
	reNothing = regexp.MustCompile(`^No [^\n]*\bfound\b[^\n]*$`)
)

func unquote(p string) string {
	if len(p) >= 2 && (p[0] == '"' || p[0] == '\'') && p[len(p)-1] == p[0] && !strings.ContainsRune(p[1:len(p)-1], rune(p[0])) {
		return p[1 : len(p)-1]
	}
	return p
}

func collapseWS(s string) string { return reBlank.ReplaceAllString(s, " ") }

// aboutNothing: a match of re in the "nothing found" answer t covers its "No" or its "found", i.e. the pattern looks
// for the answer itself ("No resources found"), not for the words that name what was looked for ("error logs").
func aboutNothing(t string, re *regexp.Regexp) bool {
	f := strings.Index(t, "found")
	for _, m := range re.FindAllStringIndex(t, -1) {
		if m[0] < 2 || f >= 0 && m[0] < f+5 && m[1] > f {
			return true
		}
	}
	return false
}

// grepLines: the matching lines of out (see the grep semantics above).
func grepLines(out string, re, reWS *regexp.Regexp) []string {
	if reWS == nil {
		reWS = re
	}
	if t := strings.TrimSpace(out); reNothing.MatchString(t) {
		if aboutNothing(t, re) || aboutNothing(collapseWS(t), reWS) {
			return []string{t}
		}
		return nil
	}
	match := func(l string) bool { return re.MatchString(l) || reWS.MatchString(collapseWS(l)) }
	var hit []string
	for _, l := range strings.Split(out, "\n") {
		if match(l) {
			hit = append(hit, strings.TrimRight(l, " \r"))
		}
	}
	if len(hit) > 0 {
		return hit
	}
	var v any
	if t := strings.TrimSpace(out); (strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[")) && json.Unmarshal([]byte(t), &v) == nil {
		for _, r := range jsonRecords(v) {
			if match(r) {
				hit = append(hit, r)
			}
		}
	}
	return hit
}

// jsonRecords: every object of v that holds no object itself, each as one line ({"k": v, ...}; keys sorted).
func jsonRecords(v any) []string {
	var out []string
	var walk func(x any) bool // reports whether x is or holds an object
	walk = func(x any) bool {
		switch t := x.(type) {
		case map[string]any:
			nested := false
			for _, c := range t {
				if walk(c) {
					nested = true
				}
			}
			if !nested {
				b, _ := json.MarshalIndent(t, "", "")
				out = append(out, strings.ReplaceAll(string(b), "\n", " "))
			}
			return true
		case []any:
			has := false
			for _, c := range t {
				if walk(c) {
					has = true
				}
			}
			return has
		}
		return false
	}
	walk(v)
	return out
}

// recorded returns the recorded output for a canonical call as text; ok=false when not recorded.
func (s *Source) recorded(tool string, a map[string]any) (string, bool, error) {
	k, err := canonical(tool, a)
	if err != nil {
		return "", false, err
	}
	raw, ok := s.cache[k]
	if !ok {
		return "", false, nil
	}
	return render(raw), true, nil
}

// render: a JSON string as its text, anything else as indented JSON; null / "" / [] / {} as "".
func render(raw json.RawMessage) string {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return str
	}
	var v any
	if json.Unmarshal(raw, &v) != nil || v == nil {
		return ""
	}
	switch x := v.(type) {
	case []any:
		if len(x) == 0 {
			return ""
		}
	case map[string]any:
		if len(x) == 0 {
			return ""
		}
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

func str(a map[string]any, k string) string {
	switch v := a[k].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func (s *Source) call(tool string, a map[string]any) (string, error) {
	switch tool {
	case "GetResources":
		return s.getResources(a)
	case "DescribeResource":
		rt := strings.ToLower(str(a, "resource_type"))
		name := str(a, "name")
		if rt == "" || name == "" {
			return "", errors.New("needs resource_type and name")
		}
		norm := resourceAliases[rt]
		if !clusterScoped[norm] && str(a, "namespace") == "" {
			return "", errors.New("needs namespace")
		}
		out, ok, err := s.recorded(tool, a)
		if err != nil {
			return "", err
		}
		if ok {
			return out, nil
		}
		if clusterScoped[norm] {
			return fmt.Sprintf("Error from server (NotFound): %s %q not found", norm, name), nil
		}
		return fmt.Sprintf("Error from server (NotFound): %s %q not found in namespace %q", rt, name, str(a, "namespace")), nil
	case "GetAppYAML":
		return s.simple(tool, a, "app_name", "Error: YAML configuration for '%s' is not recorded.")
	case "GetServiceDependencies":
		return s.simple(tool, a, "service_name", "Error: Dependencies for '%s' not recorded in trace data.")
	case "CheckServiceConnectivity":
		if str(a, "service_name") == "" || a["port"] == nil {
			return "", errors.New("needs service_name, port and namespace")
		}
		if str(a, "namespace") == "" {
			a["namespace"] = s.namespace
		}
		out, ok, err := s.recorded(tool, a)
		if err != nil || ok {
			return out, err
		}
		return "Connection failed", nil // the benchmark's replay answers an unrecorded check this way
	case "GetClusterConfiguration":
		out, ok, _ := s.recorded(tool, map[string]any{})
		if !ok {
			return "Error: Cluster configuration snapshot is not available in the dataset.", nil
		}
		return out, nil
	case "GetAlerts":
		out, ok, _ := s.recorded(tool, map[string]any{})
		if !ok {
			return "Error: Cluster alerts is not available in the dataset.", nil
		}
		if out == "" {
			return "No active metric anomalies detected at this time.", nil
		}
		return out, nil
	case "GetErrorLogs":
		svc := str(a, "service_name")
		if svc == "" {
			return "", errors.New("needs service_name and namespace")
		}
		if str(a, "namespace") == "" {
			a["namespace"] = s.namespace
		}
		k, _ := canonical(tool, a)
		raw, ok := s.cache[k]
		if !ok {
			return "Error: Error logs for the specified service are not available.", nil
		}
		none := fmt.Sprintf("No error logs found for %s in %s namespace.", svc, str(a, "namespace"))
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			if te, ok := m["total_errors"].(float64); ok && te == 0 {
				return none, nil
			}
			if p, ok := m["patterns"]; ok {
				if l, _ := p.([]any); len(l) == 0 {
					return none, nil
				}
			}
		}
		if out := render(raw); out != "" {
			return out, nil
		}
		return none, nil
	case "GetRecentLogs":
		return s.recentLogs(a)
	case "CheckNodeServiceStatus":
		node, svc := str(a, "node_name"), str(a, "service_name")
		if node == "" || svc == "" {
			return "", errors.New("needs node_name and service_name")
		}
		if svc == "kube-scheduler" && node != "master" {
			return fmt.Sprintf("Error: '%s' is not expected to run on node '%s' in this benchmark setup. Query the 'master' node instead.", svc, node), nil
		}
		out, ok, _ := s.recorded(tool, a)
		if !ok {
			return "Error: Status information for cluster control plane components is not available in the dataset", nil
		}
		return out, nil
	case "ListCodeFiles":
		return s.simple(tool, a, "app_name", "Error: Code file list for '%s' is not recorded.")
	case "GetSourceCode":
		return s.sourceCode(a)
	}
	return "", fmt.Errorf("unknown tool (known: %s)", strings.Join(Tools, ", "))
}

// Tools: the tool names this source answers.
var Tools = []string{"GetResources", "DescribeResource", "GetAppYAML", "GetRecentLogs", "GetErrorLogs",
	"CheckServiceConnectivity", "GetServiceDependencies", "GetClusterConfiguration", "GetAlerts",
	"CheckNodeServiceStatus", "ListCodeFiles", "GetSourceCode"}

func (s *Source) simple(tool string, a map[string]any, key, missing string) (string, error) {
	v := str(a, key)
	if v == "" {
		return "", fmt.Errorf("needs %s", key)
	}
	out, ok, err := s.recorded(tool, map[string]any{key: v})
	if err != nil {
		return "", err
	}
	if !ok {
		return fmt.Sprintf(missing, v), nil
	}
	return out, nil
}

func (s *Source) getResources(a map[string]any) (string, error) {
	rt := strings.ToLower(str(a, "resource_type"))
	norm, ok := resourceAliases[rt]
	if !ok {
		return fmt.Sprintf("Error: Unknown resource type '%s'", rt), nil
	}
	ns := str(a, "namespace")
	if !clusterScoped[norm] && ns == "" {
		return "", errors.New("needs namespace for " + norm)
	}
	if a["show_labels"] == true && a["output_wide"] == true {
		return "", errors.New("show_labels and output_wide are mutually exclusive")
	}
	name := str(a, "name")
	empty := fmt.Sprintf("No resources found in %s namespace.", ns)
	if clusterScoped[norm] {
		empty = fmt.Sprintf("No %s found.", norm)
	}
	out, found, err := s.recorded("GetResources", a)
	if err != nil {
		return "", err
	}
	if found && out != "" {
		return out, nil
	}
	if sel := str(a, "label_selector"); sel != "" {
		k, v, ok := strings.Cut(sel, "=")
		if !ok || strings.Contains(v, "=") || k == "" || v == "" {
			return "", errors.New("only simple label selectors key=value are supported")
		}
		base := map[string]any{"resource_type": norm, "name": name, "namespace": ns}
		labeled := copyMap(base)
		labeled["show_labels"] = true
		tbl, ok, _ := s.recorded("GetResources", labeled)
		names := map[string]bool{}
		if ok {
			for i, l := range nonEmptyLines(tbl) {
				if i > 0 && strings.Contains(l, k+"="+v) {
					names[strings.Fields(l)[0]] = true
				}
			}
		}
		if len(names) > 0 {
			view := copyMap(base)
			if a["output_wide"] == true {
				view["output_wide"] = true
			}
			if a["show_labels"] == true {
				view["show_labels"] = true
			}
			if t, ok, _ := s.recorded("GetResources", view); ok {
				ls := nonEmptyLines(t)
				keep := []string{ls[0]}
				for _, l := range ls[1:] {
					if names[strings.Fields(l)[0]] {
						keep = append(keep, l)
					}
				}
				if len(keep) > 1 {
					return strings.Join(keep, "\n"), nil
				}
			}
		}
		return fmt.Sprintf("No matching %s found for selector %q.", norm, sel), nil
	}
	if a["output_yaml"] == true || a["output"] == "yaml" {
		return fmt.Sprintf("Error: YAML snapshot for %s %q is not recorded.", norm, name), nil
	}
	if found || name == "" {
		return empty, nil
	}
	if clusterScoped[norm] {
		return fmt.Sprintf("Error from server (NotFound): %s %q not found", norm, name), nil
	}
	return fmt.Sprintf("Error from server (NotFound): %s %q not found in namespace %q", norm, name, ns), nil
}

// NodeRow: one row of the recorded node list (nodecomponents.Reader shape, without importing it).
type NodeRow struct{ Name, Status, Roles string }

// NodeRows: the recorded `kubectl get nodes` table, for a platform-side reader (not recorded in Calls: the model did
// not ask for it).
func (s *Source) NodeRows() ([]NodeRow, error) {
	out, err := s.getResources(map[string]any{"resource_type": "nodes"})
	if err != nil {
		return nil, err
	}
	ls := nonEmptyLines(out)
	if len(ls) < 2 || !strings.HasPrefix(strings.TrimSpace(ls[0]), "NAME") {
		return nil, fmt.Errorf("no node table recorded (%s)", clip(strings.TrimSpace(out), 120))
	}
	var rows []NodeRow
	for _, l := range ls[1:] {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		r := NodeRow{Name: f[0], Status: f[1]}
		if len(f) > 2 {
			r.Roles = f[2]
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// Peek: one tool call answered for a platform-side reader (the domain triage's first look): the same answer the model
// would get, without the text cap, not recorded in Calls (the model did not ask for it).
func (s *Source) Peek(tool string, args map[string]any) (string, error) {
	return s.call(tool, copyMap(args))
}

// NodeServiceStatus: the recorded CheckNodeServiceStatus answer for a platform-side reader (not recorded in Calls).
func (s *Source) NodeServiceStatus(node, service string) (string, error) {
	return s.call("CheckNodeServiceStatus", map[string]any{"node_name": node, "service_name": service})
}

func copyMap(m map[string]any) map[string]any {
	o := make(map[string]any, len(m))
	for k, v := range m {
		o[k] = v
	}
	return o
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	if len(out) == 0 {
		out = []string{""}
	}
	return out
}

func (s *Source) recentLogs(a map[string]any) (string, error) {
	svc := str(a, "service_name")
	if svc == "" {
		return "", errors.New("needs service_name and namespace")
	}
	if ns := str(a, "namespace"); ns != "" && ns != s.namespace {
		return fmt.Sprintf("Error: GetRecentLogs expected namespace '%s', got '%s'.", s.namespace, ns), nil
	}
	lines := 50
	if f, ok := a["lines"].(float64); ok && f > 0 && f <= 500 {
		lines = int(f)
	}
	var out []string
	for _, src := range []struct{ key, head string }{
		{svc, "From " + svc + " logs:"},
		{svc + ".previous", "From previous container logs:"},
		{svc + ".istio-proxy", "From istio-proxy logs:"},
	} {
		entries := logEntries(s.logs[src.key])
		if len(entries) == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, src.head)
		if len(entries) > lines {
			entries = entries[len(entries)-lines:]
		}
		out = append(out, entries...)
	}
	if len(out) == 0 {
		return fmt.Sprintf("No recent logs found for %s in %s namespace.", svc, s.namespace), nil
	}
	return strings.Join(out, "\n"), nil
}

func logEntries(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var l []any
	if json.Unmarshal(raw, &l) == nil {
		var out []string
		for _, e := range l {
			t := fmt.Sprint(e)
			if s, ok := e.(string); ok {
				t = s
			}
			if strings.TrimSpace(t) != "" {
				out = append(out, t)
			}
		}
		return out
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		var out []string
		for _, t := range strings.Split(s, "\n") {
			if strings.TrimSpace(t) != "" {
				out = append(out, t)
			}
		}
		return out
	}
	return nil
}

func (s *Source) sourceCode(a map[string]any) (string, error) {
	app, path := str(a, "app_name"), str(a, "file_path")
	if app == "" || path == "" {
		return "", errors.New("needs app_name and file_path")
	}
	listed, msg := s.codeFiles(app)
	if msg != "" {
		return msg, nil
	}
	if !slicesContains(listed, path) {
		return fmt.Sprintf("Error: file_path must exactly match a path returned by ListCodeFiles(app_name='%s').", app), nil
	}
	return s.readCode(app, path)
}

// codeFiles: the paths the recorded ListCodeFiles output lists for app (msg = the tool's answer when there is none).
func (s *Source) codeFiles(app string) (paths []string, msg string) {
	k, _ := canonical("ListCodeFiles", map[string]any{"app_name": app})
	raw, ok := s.cache[k]
	if !ok {
		return nil, fmt.Sprintf("Error: Code file list for '%s' is not recorded.", app)
	}
	var listing struct {
		Files []struct {
			Path string `json:"path"`
		} `json:"files"`
	}
	_ = json.Unmarshal(raw, &listing)
	for _, f := range listing.Files {
		paths = append(paths, f.Path)
	}
	return paths, ""
}

// readCode reads one listed file of code/<app>/, refusing anything that resolves outside that directory.
func (s *Source) readCode(app, path string) (string, error) {
	clean := filepath.Clean(path)
	if filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") || strings.Contains(app, "/") || strings.Contains(app, "..") {
		return "Error: absolute paths and parent-directory traversal are not accepted.", nil
	}
	root := filepath.Join(s.dir, "code", app)
	full := filepath.Join(root, clean)
	if !strings.HasPrefix(full, root+string(filepath.Separator)) {
		return "Error: file_path resolves outside the selected service code directory.", nil
	}
	b, err := os.ReadFile(full)
	if err != nil {
		return fmt.Sprintf("Error: Source file '%s' for '%s' is not found in this case.", path, app), nil
	}
	return string(b), nil
}

// codeView: GetSourceCode with CodePath on. With file_path: the file with line numbers ("<n>: <text>"); paged from
// "start_line" when paged (no grep), so a long file can be read to its end. Without file_path: every listed file of
// the service, "<path>:<n>: <text>" (meant for grep; unpaged it is cut like any long result).
func (s *Source) codeView(a map[string]any, paged bool) (string, error) {
	app, path := str(a, "app_name"), str(a, "file_path")
	if app == "" {
		return "", errors.New("needs app_name (and file_path, or none to search every listed file)")
	}
	listed, msg := s.codeFiles(app)
	if msg != "" {
		return msg, nil
	}
	if path == "" {
		var sb strings.Builder
		for _, p := range listed {
			text, _ := s.readCode(app, p)
			if strings.HasPrefix(text, "Error:") {
				continue
			}
			for i, l := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
				fmt.Fprintf(&sb, "%s:%d: %s\n", p, i+1, l)
			}
		}
		if sb.Len() == 0 {
			return fmt.Sprintf("Error: no readable source files for '%s'.", app), nil
		}
		return strings.TrimRight(sb.String(), "\n"), nil
	}
	if !slicesContains(listed, path) {
		return fmt.Sprintf("Error: file_path must exactly match a path returned by ListCodeFiles(app_name='%s').", app), nil
	}
	text, err := s.readCode(app, path)
	if err != nil || strings.HasPrefix(text, "Error:") {
		return text, err
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if !paged {
		var sb strings.Builder
		for i, l := range lines {
			fmt.Fprintf(&sb, "%d: %s\n", i+1, l)
		}
		return strings.TrimRight(sb.String(), "\n"), nil
	}
	start := 1
	if f, ok := a["start_line"].(float64); ok && f >= 1 {
		start = int(f)
	}
	if start > len(lines) {
		return fmt.Sprintf("Error: start_line %d is past the end of '%s' (%d lines).", start, path, len(lines)), nil
	}
	max := s.MaxText
	if max == 0 {
		max = MaxText
	}
	max -= 120 // room for the paging note, so the page is never cut by the generic clip
	var sb strings.Builder
	end, runes := start-1, 0
	for i := start - 1; i < len(lines); i++ {
		l := fmt.Sprintf("%d: %s\n", i+1, lines[i])
		n := len([]rune(l))
		if runes > 0 && runes+n > max {
			break
		}
		sb.WriteString(l)
		runes += n
		end = i + 1
	}
	out := strings.TrimRight(sb.String(), "\n")
	if end < len(lines) {
		out += fmt.Sprintf("\n…[lines %d-%d of %d; continue with \"start_line\":%d, or search with | grep <regex>]", start, end, len(lines), end+1)
	}
	return out, nil
}

func slicesContains(l []string, v string) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

// QueryLanguage implements the prompt's QueryHelp.
func (s *Source) QueryLanguage() string {
	if s.CodePath {
		return queryLanguage + codePathHelp
	}
	return queryLanguage
}

const queryLanguage = `QUERY LANGUAGE (source "tools": recorded outputs of read-only diagnostic tools, taken when the incident was live;
every query and claim uses "source":"tools" and "expr": "<Tool> <JSON arguments>", optionally followed by "| grep <RE2>"):
  GetResources {"resource_type":"pods","namespace":"<ns>"}          kubectl get; optional "name", "output_wide":true or
                     "show_labels":true (not both), "label_selector":"k=v", "output_yaml":true (deployments, services,
                     configmaps, secrets, serviceaccounts, ...). Kinds: pods services deployments replicasets
                     statefulsets daemonsets endpoints events configmaps secrets serviceaccounts pvc pv storageclasses
                     nodes namespaces resourcequota networkpolicies ingresses jobs.
  DescribeResource {"resource_type":"pods","name":"<exact name>","namespace":"<ns>"}   kubectl describe (events, conditions)
  GetAppYAML {"app_name":"<service>"}               the service's manifest (resources, probes, env, image)
  GetRecentLogs {"namespace":"<ns>","service_name":"<service>"}   recent container logs (+ previous container)
  GetErrorLogs {"namespace":"<ns>","service_name":"<service>"}    error-log patterns with counts
  CheckServiceConnectivity {"service_name":"<service>","port":<int>,"namespace":"<ns>"}   in-cluster TCP check
  GetServiceDependencies {"service_name":"<service>"}   upstream / downstream services
  GetClusterConfiguration                              nodes: taints, conditions, allocatable, labels
  GetAlerts                                            metric anomaly alerts (latency, errors, cpu / memory)
  CheckNodeServiceStatus {"node_name":"<node>","service_name":"kubelet|containerd|kube-proxy|kube-scheduler"}
  ListCodeFiles {"app_name":"<service>"}   then   GetSourceCode {"app_name":"<service>","file_path":"<listed path>"}
  Results longer than ~3500 characters are truncated: add "| grep <regex>" to get only the matching lines; with grep the
  value is the number of matching lines (0 = none), so claims can say "| grep CrashLoopBackOff" expect ">= 1", or a
  pattern expect "== 0" for absence. Without grep, claim text with "contains <substring>". grep takes the pattern
  without quotes, ignores how much blank space separates words, finds no "error" in a "No error logs found" answer,
  and on JSON output (when no single line matches) matches each record as one line, so "NAME.*VALUE" can join two
  fields of it.
  A tool output that was not recorded answers like the live tool would for a missing object (NotFound, "No resources
  found", "Connection failed").
`

// QueryExamples implements the prompt's QueryExamples.
func (s *Source) QueryExamples() (string, string, string, string) {
	ns := s.namespace
	if ns == "" {
		ns = "default"
	}
	return fmt.Sprintf(`GetResources {"resource_type":"pods","namespace":%q,"output_wide":true}`, ns),
		`GetAlerts`,
		fmt.Sprintf(`GetResources {"resource_type":"events","namespace":%q} | grep (?i)failed`, ns), ">= 1"
}

// codePathHelp: the QueryLanguage section added with CodePath on. Generic operations knowledge only.
const codePathHelp = `
READING THE CODE (ListCodeFiles / GetSourceCode hold the application code as it ran during the incident):
  GetSourceCode {"app_name":"<service>"} | grep <RE2>   searches every listed file of the service at once; each line is
                     "<path>:<line>: <text>". GetSourceCode on one file numbers its lines; a long file is paged:
                     add "start_line":<n> to read on. Search before reading whole files; read around a hit by paging.
  Start with ONE search of the whole service for wasteful or suspicious work (a handful of lines in clean code):
    GetSourceCode {"app_name":"<service>"} | grep (?i)for\s*\{|while\s*\(?\s*(true|1)\b|time\.(now|since)|sleep|open\(|create\(|readfile|writefile|readall|\.write\(|csv\.|append\(
  Narrower searches for a second look:
    CPU busy work      (?i)for\s*\{|while\s*\(?\s*(true|1)\b|time\.(now|since)|date\.now|stopwatch|elapsed
    file reads/writes  (?i)open\(|create\(|readfile|writefile|readall|readlines|\.write\(|csv\.|fs\.|file\.
    memory growth      (?i)append\(|\.push\(|\.add\(|\.extend\(|make\(|cache|global
    added latency      (?i)sleep|delay|settimeout|time\.after
    lost parameters    (?i)=\s*(nil|null|none|""|''|0)\s*;?\s*$

CODE DEFECT OR RESOURCE PROBLEM — decide by reading the code, not by the symptom alone:
  - CPU saturation or throttling, slow responses, filesystem read / write surges, memory growth or OOM kills on one
    service look the same whether a limit is too low, the load is too high, or the service's own code does wasteful
    work on every request. Before concluding a resource cause (CPU overload, a memory limit too low), search the code
    of the service that shows the symptom (before spending queries on limits and events). The root cause is a code
    defect of that service when a request handler does, unconditionally on every request: a busy-wait loop (spinning
    until some time has passed: CPU), file opens / reads in a loop (excessive file reads), file creates / writes in a
    loop (excessive file writes), allocations kept or grown per request (memory leak), or a sleep (artificial delay).
    Name the defect by what the code does, and check it fits the symptom: spinning on the clock → busy loop; a file
    opened and read / parsed repeatedly per request → file reads (it shows as CPU load and latency, rarely as a
    filesystem alert); files created / written per request → file writes; a sleep → delay (latency without CPU);
    data kept or grown per request → leak (memory growth, OOM kills).
  - Normal code also has loops, retries and sleeps: start-up retry loops, signal handlers, sleeps whose length comes
    from configuration that is not set. Those are not defects. The check costs one to three queries: one search of
    the service, then read around a hit. No hit on a request path means the code is clean: stop searching and keep
    the resource cause.
  - Requests failing with application errors (HTTP 4xx / 5xx, Internal / Unknown / NotFound / invalid argument,
    wrong or mismatching values) while the pods are Running and Ready: run GetErrorLogs for the entry service and for
    each service it calls before looking at Kubernetes objects, and read the code. Creation failures in the event
    history (a missing object that has since been created, pods that later started) explain the past, not errors
    that continue while every pod runs. A receiving service that logs a null, empty or missing field points at
    the caller's code that builds the request. Tell the code defects apart by what the code does:
      missing parameter    a value is blanked (set to nil / empty / zero) before it is SENT to another service, so
                           the receiver gets a request without it;
      wrong argument order two values are swapped before a call, so the receiver gets them in each other's place;
      wrong return         the function itself answers wrongly: an error forced or made up, a found item answered as
                           not found, an early return on a condition the code made always true.
    The faulty object is the service whose code holds the defect — often the caller, not the service logging errors.
  - Cite the code in a claim: GetSourceCode {"app_name":"<service>","file_path":"<path>"} | grep <one distinctive
    offending statement> expect ">= 1". grep matches one line at a time ("\n" never matches): pick a single line.
  - The defect kinds above are not categories. "category" stays a word from the CATEGORY VOCABULARY (an application
    code defect is bad_deployment, a leak memory_leak; where "code"); a defect kind goes only into a field that asks
    for one.
`
