package bundle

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
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/logpat"
)

// SourceName is the registry name of the bundle source.
const SourceName = "bundle"

const (
	maxTextLen  = 200
	maxJSONLen  = 300
	maxRegexLen = 200
)

// Source returns the read-only port.Source over this bundle.
func (b *Bundle) Source() port.Source { return source{b} }

type source struct{ b *Bundle }

func (s source) Name() string { return SourceName }

func (s source) Query(ctx context.Context, q port.Query) (port.Result, error) {
	if err := ctx.Err(); err != nil {
		return port.Result{}, err
	}
	return s.b.Eval(q.Expr)
}

// Eval runs one query expression against the sanitized bundle.
func (b *Bundle) Eval(expr string) (port.Result, error) {
	kind, rest, ok := strings.Cut(strings.TrimSpace(expr), ":")
	if !ok {
		return port.Result{}, fmt.Errorf("bundle: query %q: want <kind>:..., kind ∈ metric|k8s|logs|events", expr)
	}
	switch kind {
	case "metric":
		return b.metric(rest)
	case "k8s":
		return b.k8s(rest)
	case "logs", "events":
		pat, ok := strings.CutPrefix(rest, "grep:")
		if !ok {
			return port.Result{}, fmt.Errorf("bundle: query %q: want %s:grep:<regex>", expr, kind)
		}
		lines := b.LogLines()
		if kind == "events" {
			lines = b.EventLines()
		}
		return grep(lines, logpat.Unquote(pat))
	}
	return port.Result{}, fmt.Errorf("bundle: unknown query kind %q", kind)
}

func (b *Bundle) series() map[string]any {
	m, _ := b.view["metrics"].(map[string]any)
	s, _ := m["series"].(map[string]any)
	return s
}

// SeriesNames: available metric series with their non-null point counts.
func (b *Bundle) SeriesNames() map[string]int {
	out := map[string]int{}
	for k, v := range b.series() {
		out[k] = len(points(v))
	}
	return out
}

func points(v any) []float64 {
	arr, _ := v.([]any)
	var out []float64
	for _, p := range arr {
		pair, ok := p.([]any)
		if !ok || len(pair) < 2 {
			continue
		}
		if f, ok := num(pair[1]); ok {
			out = append(out, f)
		}
	}
	return out
}

func num(v any) (float64, bool) {
	switch t := v.(type) {
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case float64:
		return t, true
	case int:
		return float64(t), true
	}
	return 0, false
}

func (b *Bundle) metric(rest string) (port.Result, error) {
	name, agg, ok := strings.Cut(rest, ":")
	if !ok {
		return port.Result{}, fmt.Errorf("bundle: metric query %q: want metric:<series>:<agg>", rest)
	}
	raw, ok := b.series()[name]
	if !ok {
		return port.Result{}, fmt.Errorf("bundle: unknown metric series %q", name)
	}
	ps := points(raw)
	if len(ps) == 0 {
		return port.Result{Text: "no data"}, nil
	}
	var v float64
	switch agg {
	case "max":
		v = ps[0]
		for _, p := range ps {
			v = max(v, p)
		}
	case "min":
		v = ps[0]
		for _, p := range ps {
			v = min(v, p)
		}
	case "last":
		v = ps[len(ps)-1]
	case "first":
		v = ps[0]
	case "avg":
		for _, p := range ps {
			v += p
		}
		v /= float64(len(ps))
	case "delta":
		v = ps[len(ps)-1] - ps[0]
	default:
		return port.Result{}, fmt.Errorf("bundle: unknown aggregation %q (max|min|last|first|avg|delta)", agg)
	}
	return port.Result{Value: &v, Series: len(ps)}, nil
}

var k8sAliases = map[string][]string{
	"restart_count":  {"pod_snapshot[0].restart_count"},
	"phase":          {"pod_snapshot[0].phase"},
	"waiting_reason": {"pod_snapshot[0].waiting_reason"},
	"last_exit_code": {"pod_snapshot[0].last_terminated.exit_code", "pod_snapshot[0].current_terminated.exit_code"},
	"last_reason":    {"pod_snapshot[0].last_terminated.reason", "pod_snapshot[0].current_terminated.reason"},
}

func (b *Bundle) k8s(path string) (port.Result, error) {
	root, ok := b.view["kubernetes"]
	if !ok {
		return port.Result{}, fmt.Errorf("bundle: no kubernetes section")
	}
	candidates := []string{path}
	if al, ok := k8sAliases[path]; ok {
		candidates = al
	} else if strings.HasPrefix(path, "limits.") || strings.HasPrefix(path, "requests.") {
		c := b.firstContainer()
		if c == "" {
			return port.Result{}, fmt.Errorf("bundle: no container resources")
		}
		candidates = []string{"resources.containers." + c + "." + path}
	}
	var lastErr error
	for i, p := range candidates {
		v, err := walk(root, p)
		if err != nil {
			lastErr = err
			continue
		}
		if v == nil && i < len(candidates)-1 {
			continue // alias fallback
		}
		return toResult(p, v), nil
	}
	return port.Result{}, lastErr
}

func (b *Bundle) firstContainer() string {
	k, _ := b.view["kubernetes"].(map[string]any)
	r, _ := k["resources"].(map[string]any)
	cs, _ := r["containers"].(map[string]any)
	names := make([]string, 0, len(cs))
	for n := range cs {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

var segRe = regexp.MustCompile(`^([^\[\]]+)((?:\[\d+\])*)$`)
var idxRe = regexp.MustCompile(`\[(\d+)\]`)

// walk follows a dotted path with [i] indexes. Missing keys are errors; an explicit null is (nil, nil).
func walk(root any, path string) (any, error) {
	cur := root
	for _, seg := range strings.Split(path, ".") {
		m := segRe.FindStringSubmatch(seg)
		if m == nil {
			return nil, fmt.Errorf("bundle: bad path segment %q in %q", seg, path)
		}
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("bundle: unknown path %q (%q is not an object)", path, m[1])
		}
		cur, ok = obj[m[1]]
		if !ok {
			return nil, fmt.Errorf("bundle: unknown path %q (no key %q)", path, m[1])
		}
		for _, im := range idxRe.FindAllStringSubmatch(m[2], -1) {
			i, _ := strconv.Atoi(im[1])
			arr, ok := cur.([]any)
			if !ok || i >= len(arr) {
				return nil, fmt.Errorf("bundle: unknown path %q (index %d out of range)", path, i)
			}
			cur = arr[i]
		}
	}
	return cur, nil
}

func toResult(path string, v any) port.Result {
	switch t := v.(type) {
	case nil:
		return port.Result{Text: "null"}
	case json.Number, float64:
		f, _ := num(t)
		return port.Result{Value: &f, Series: 1}
	case bool:
		f := 0.0
		if t {
			f = 1
		}
		return port.Result{Value: &f, Text: strconv.FormatBool(t), Series: 1}
	case string:
		r := port.Result{Text: truncate(t, maxTextLen)}
		if strings.Contains(path, "limits") || strings.Contains(path, "requests") {
			if f, ok := ParseQuantity(t); ok {
				r.Value = &f
			}
		}
		return r
	default:
		js, _ := json.Marshal(t)
		n := 0
		switch c := t.(type) {
		case []any:
			n = len(c)
		case map[string]any:
			n = len(c)
		}
		return port.Result{Text: truncate(string(js), maxJSONLen), Series: n}
	}
}

// ParseQuantity parses a Kubernetes quantity (512Mi, 1Gi, 40m, 2, 1.5) into bytes / cores.
func ParseQuantity(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	suffixes := []struct {
		suf string
		mul float64
	}{
		{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40},
		{"k", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}, {"m", 1e-3},
	}
	for _, x := range suffixes {
		if n, ok := strings.CutSuffix(s, x.suf); ok {
			f, err := strconv.ParseFloat(n, 64)
			return f * x.mul, err == nil
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func grep(lines []string, pat string) (port.Result, error) {
	if len(pat) > maxRegexLen {
		return port.Result{}, fmt.Errorf("bundle: regex longer than %d chars", maxRegexLen)
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return port.Result{}, fmt.Errorf("bundle: bad regex: %w", err)
	}
	n, first := 0, ""
	for _, l := range lines {
		if re.MatchString(l) {
			if n == 0 {
				first = truncate(l, maxTextLen)
			}
			n++
		}
	}
	v := float64(n)
	return port.Result{Value: &v, Text: first, Series: n}, nil
}

// LogLines: every log line in the bundle (all instances and views), de-duplicated, as
// "SEVERITY message". Order: previous instance, then current, then cloud logging.
func (b *Bundle) LogLines() []string {
	logs, _ := b.view["logs"].(map[string]any)
	var out []string
	seen := map[string]bool{}
	add := func(v any) {
		arr, _ := v.([]any)
		for _, e := range arr {
			line, key := renderLog(e)
			if line == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, line)
		}
	}
	addInst := func(inst any) {
		m, _ := inst.(map[string]any)
		for _, k := range []string{"tail", "lines", "exception_hits", "errors_warnings"} {
			add(m[k])
		}
	}
	if k, ok := logs["kubectl"].(map[string]any); ok {
		addInst(k["previous_instance"])
		addInst(k["current_instance"])
	}
	addInst(logs["cloud_logging"])
	return out
}

func renderLog(e any) (line, key string) {
	var m map[string]any
	switch t := e.(type) {
	case map[string]any:
		m = t
	case string:
		if err := json.Unmarshal([]byte(t), &m); err != nil {
			return t, t
		}
	default:
		return "", ""
	}
	sev, _ := m["severity"].(string)
	msg, _ := m["message"].(string)
	if msg == "" {
		js, _ := json.Marshal(m)
		msg = string(js)
	}
	tm, _ := m["time"].(string)
	line = strings.TrimSpace(sev + " " + msg)
	return line, tm + "|" + line
}

// EventLines: Kubernetes events as "Type Reason: message".
func (b *Bundle) EventLines() []string {
	k, _ := b.view["kubernetes"].(map[string]any)
	ev, _ := k["events"].(map[string]any)
	var out []string
	for _, src := range []string{"kubectl", "cloud_logging"} {
		s, _ := ev[src].(map[string]any)
		arr, _ := s["events"].([]any)
		for _, e := range arr {
			m, _ := e.(map[string]any)
			if m == nil {
				continue
			}
			t, _ := m["type"].(string)
			r, _ := m["reason"].(string)
			msg, _ := m["message"].(string)
			out = append(out, fmt.Sprintf("%s %s: %s", t, r, msg))
		}
	}
	return out
}

// Overview: the non-query context given to a diagnoser (the alert, roughly): what happened and
// what can be queried. It carries no metric values, log lines or answers.
func (b *Bundle) Overview() string {
	var sb strings.Builder
	str := func(k string) string { s, _ := b.view[k].(string); return s }
	fmt.Fprintf(&sb, "workload: %s (namespace %s), container %s\n", AnonWorkload, AnonNamespace, str("container"))
	fmt.Fprintf(&sb, "observed at: %s, window: %v s", str("time"), b.view["window_sec"])
	if k := str("incident_kind"); k != "" {
		fmt.Fprintf(&sb, ", kind: %s", k)
	}
	sb.WriteString("\n")
	if tr, ok := b.view["trigger"].(map[string]any); ok {
		cp := map[string]any{}
		for k, v := range tr {
			if k != "source" {
				cp[k] = v
			}
		}
		js, _ := json.Marshal(cp)
		fmt.Fprintf(&sb, "trigger: %s\n", js)
	}
	if sy, ok := b.view["symptoms"].([]any); ok {
		for _, s := range sy {
			fmt.Fprintf(&sb, "symptom: %v\n", s)
		}
	}
	names := b.SeriesNames()
	keys := make([]string, 0, len(names))
	for k := range names {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	sb.WriteString("metric series (non-null points):")
	for _, k := range keys {
		fmt.Fprintf(&sb, " %s(%d)", k, names[k])
	}
	sb.WriteString("\n")
	fmt.Fprintf(&sb, "log lines: %d, kubernetes events: %d\n", len(b.LogLines()), len(b.EventLines()))
	if k, ok := b.view["kubernetes"].(map[string]any); ok {
		ks := make([]string, 0, len(k))
		for key := range k {
			ks = append(ks, key)
		}
		sort.Strings(ks)
		fmt.Fprintf(&sb, "k8s top-level keys: %s; containers: %s\n", strings.Join(ks, ", "), b.firstContainer())
	}
	if o, ok := b.view["observability"].(map[string]any); ok {
		js, _ := json.Marshal(o)
		fmt.Fprintf(&sb, "observability: %s\n", js)
	}
	return sb.String()
}

// Symptom builds the symptom/v1 the bundle stands for (anonymized target; the incident id is kept
// in labels for bookkeeping).
func (b *Bundle) Symptom() contract.Symptom {
	str := func(k string) string { s, _ := b.view[k].(string); return s }
	var sum []string
	if sy, ok := b.view["symptoms"].([]any); ok {
		for _, s := range sy {
			sum = append(sum, fmt.Sprint(s))
		}
	}
	at, _ := time.Parse(time.RFC3339, str("time"))
	return contract.Symptom{
		Schema:      contract.SchemaSymptom,
		ID:          b.ID,
		Fingerprint: "bundle/" + b.ID,
		Kind:        "custom",
		Target:      contract.Target{Kind: "k8s-workload", Name: AnonWorkload, Namespace: AnonNamespace},
		Source:      "case",
		StartsAt:    at,
		Summary:     strings.Join(sum, " / "),
		Labels:      map[string]string{"bundle": b.ID},
	}
}
