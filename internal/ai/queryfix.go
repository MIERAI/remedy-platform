package ai

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// Query hygiene (design §4.2): "no conclusion" came mostly from the query budget running out on queries that could
// not answer — PromQL that does not parse (a range inside the braces), labels that do not exist (the model guesses
// destination / result="error"). Three things, none of which changes what a claim must show:
//
//   - repair: a few unambiguous slips are rewritten before the query runs (the same rewrite applies to the claim's
//     re-check, so the recorded expression is what ran); the model is told;
//   - syntax errors are free: a query Prometheus refuses to parse does not use up the budget (at most maxRefunds);
//   - label discovery: a query with no data is answered with the label sets that DO exist for its metrics (series API,
//     the symptom's namespace, the last hour) — free, so the next query can use real labels;
//   - adaptive budget: when the budget runs out while the last queries all returned data (the model is narrowing in),
//     2 more queries are granted, at most twice.

const (
	maxRefunds  = 6
	maxBonus    = 4
	bonusStep   = 2
	hintMetrics = 2
)

// labelLister: a source that can list the series a selector matches (prometheus.Source).
type labelLister interface {
	LabelSets(ctx context.Context, selector string, at time.Time, window time.Duration, limit, maxValues int) (map[string][]string, int, error)
}

var (
	rangeInBracesRe = regexp.MustCompile(`\{([^{}]*?)\s*,?\s*(\[[0-9]+[smhdwy](?::[0-9]*[smhdwy]?)?\])\s*\}`)
	doubleEqRe      = regexp.MustCompile(`(\{[^{}]*?\b[a-zA-Z_][a-zA-Z0-9_]*)\s*==\s*"`)
	metricRe        = regexp.MustCompile(`([a-zA-Z_:][a-zA-Z0-9_:]*)\s*(\{|\[|$|\)|\s)`)
)

// promqlWords: PromQL functions, aggregations and keywords (never a metric name).
var promqlWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`sum min max avg count stddev stdvar topk bottomk quantile count_values group by without on ignoring
		group_left group_right and or unless bool offset rate irate increase delta idelta deriv predict_linear histogram_quantile
		avg_over_time min_over_time max_over_time sum_over_time count_over_time quantile_over_time stddev_over_time last_over_time
		present_over_time absent absent_over_time abs ceil floor round clamp clamp_min clamp_max changes resets label_replace
		label_join vector scalar time timestamp sort sort_desc exp ln log2 log10 sqrt day_of_month day_of_week hour minute month
		year days_in_month inf nan e`) {
		promqlWords[w] = true
	}
}

// RepairPromQL: unambiguous slips rewritten (a range selector inside the braces: m{a="b"[5m]} → m{a="b"}[5m];
// == inside a matcher). The notes say what changed ("" = nothing).
func RepairPromQL(expr string) (string, string) {
	var notes []string
	if out := rangeInBracesRe.ReplaceAllString(expr, "{$1}$2"); out != expr {
		expr = out
		notes = append(notes, "moved the [range] out of the {…} label matchers")
	}
	if out := doubleEqRe.ReplaceAllString(expr, `$1="`); out != expr {
		expr = out
		notes = append(notes, "label matchers use =, not ==")
	}
	return expr, strings.Join(notes, "; ")
}

// isPromQL: an expression for a Prometheus-like source (not logs: / traces: / the bundle language).
func isPromQL(expr string) bool {
	for _, p := range []string{"logs:", "traces:", "metric:", "k8s:", "events:"} {
		if strings.HasPrefix(strings.TrimSpace(expr), p) {
			return false
		}
	}
	return true
}

func isSyntaxError(err error) bool {
	m := err.Error()
	return strings.Contains(m, "bad_data") || strings.Contains(m, "parse error")
}

func hasData(r port.Result) bool { return r.Value != nil || r.Series > 0 }

// grant: 2 more queries when the last ones all returned data (at most maxBonus in all).
func (st *runState) grant() bool {
	n := len(st.recent)
	if st.bonus >= maxBonus || n < 2 || !st.recent[n-1] || !st.recent[n-2] {
		return false
	}
	st.bonus += bonusStep
	st.log = append(st.log, fmt.Sprintf("[platform] the last queries returned data: %d more queries granted", bonusStep))
	return true
}

// labelHint: for a query without data, the label sets that exist for its metrics in the symptom's namespace.
func (st *runState) labelHint(ctx context.Context, source, expr string, at time.Time) string {
	src, ok := st.d.Sources.Get(source)
	if !ok || !isPromQL(expr) {
		return ""
	}
	ll, ok := src.(labelLister)
	if !ok {
		return ""
	}
	var b strings.Builder
	seen := map[string]bool{}
	for _, m := range metricRe.FindAllStringSubmatch(expr, -1) {
		name := m[1]
		if promqlWords[name] || seen[name] || strings.Contains(expr, `"`+name+`"`) || isDuration(name) {
			continue
		}
		seen[name] = true
		if len(seen) > hintMetrics {
			break
		}
		sel := name
		if ns := st.s.Target.Namespace; ns != "" {
			sel = fmt.Sprintf(`%s{namespace=%q}`, name, ns)
		}
		sets, n, err := ll.LabelSets(ctx, sel, at, time.Hour, 200, 6)
		switch {
		case err != nil:
			continue
		case n == 0:
			fmt.Fprintf(&b, "\n  [platform] %s has no series here in the last hour (wrong metric name or namespace?)", sel)
		default:
			keys := make([]string, 0, len(sets))
			for k := range sets {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			var parts []string
			for _, k := range keys {
				parts = append(parts, k+"=["+strings.Join(sets[k], ",")+"]")
			}
			fmt.Fprintf(&b, "\n  [platform] no data; the labels that exist for %s (%d series): %s", sel, n, truncate(strings.Join(parts, " "), 700))
		}
	}
	return b.String()
}

var durRe = regexp.MustCompile(`^[0-9]+[smhdwy]$`)

func isDuration(s string) bool { return durRe.MatchString(s) }

var (
	selectorRe = regexp.MustCompile(`([a-zA-Z_:][a-zA-Z0-9_:]*)\s*\{([^}]*)\}`)
	matcherRe  = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(=~|!~|!=|=)\s*"([^"]*)"`)
)

// unseenValues: equality matchers (= / !=) of expr whose value never occurs for that label on the selector's metric in
// the symptom's namespace in the last hour, with the values that do — a guessed value (status_code!="STATUS_CODE_OK"
// where only STATUS_CODE_UNSET / STATUS_CODE_ERROR exist selects everything; = selects nothing). Asked for every
// query, with or without data: a query can return data and still rest on a guessed value. "" = none or unknown
// (value list truncated, series limit reached, no lister).
func (st *runState) unseenValues(ctx context.Context, source, expr string, at time.Time) string {
	src, ok := st.d.Sources.Get(source)
	if !ok || !isPromQL(expr) {
		return ""
	}
	ll, ok := src.(labelLister)
	if !ok {
		return ""
	}
	var notes []string
	asked := 0
	for _, sm := range selectorRe.FindAllStringSubmatch(expr, -1) {
		name := sm[1]
		if promqlWords[name] {
			continue
		}
		type m struct{ label, op, value string }
		var ms []m
		for _, x := range matcherRe.FindAllStringSubmatch(sm[2], -1) {
			if (x[2] == "=" || x[2] == "!=") && x[1] != "namespace" && x[3] != "" {
				ms = append(ms, m{x[1], x[2], x[3]})
			}
		}
		if len(ms) == 0 || asked >= hintMetrics {
			continue
		}
		asked++
		sel := name
		if ns := st.s.Target.Namespace; ns != "" {
			sel = fmt.Sprintf(`%s{namespace=%q}`, name, ns)
		}
		sets, n, err := ll.LabelSets(ctx, sel, at, time.Hour, 500, 12)
		if err != nil || n == 0 || n >= 500 {
			continue
		}
		for _, x := range ms {
			vals := sets[x.label]
			complete, seen := true, false
			for _, v := range vals {
				if strings.HasPrefix(v, "… ") {
					complete = false
				}
				if v == x.value {
					seen = true
				}
			}
			if seen || !complete {
				continue
			}
			what := "selects nothing"
			if x.op == "!=" {
				what = "excludes nothing"
			}
			if len(vals) == 0 {
				notes = append(notes, fmt.Sprintf("%s has no label %s here (%s%s%q %s)", name, x.label, x.label, x.op, x.value, what))
			} else {
				notes = append(notes, fmt.Sprintf("%s%s%q on %s %s: the values of %s seen here are [%s]", x.label, x.op, x.value, name, what, x.label, strings.Join(vals, ",")))
			}
		}
	}
	if len(notes) == 0 {
		return ""
	}
	return "\n  [platform] label value never observed — " + truncate(strings.Join(notes, "; "), 700)
}
