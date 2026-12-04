// Package alerthistory: how an alert behaved before this incident (design §6.18). A chronically noisy alert — one
// that fired most of the recent hours already — gets an incident like any other and can pull a cascade's root
// attribution to itself. Read-only PromQL over ALERTS:
//
//   - firing fraction: the share of the `window` (default 6h) before the incident's start (minus `gap`, 15m) in which
//     this alert (same labels) was firing;
//   - chronic: that fraction ≥ `chronic` (default 0.5) — it was already firing before the current window;
//   - worse: the alerting rule's own expression, restricted to this alert's series, now ≥ `step` (default 2) × its
//     median while firing in the window — a chronic alert that clearly got worse is a real signal again.
//
// Labels remedy_alert_firing_frac, remedy_alert_chronic (1 / 0), remedy_alert_worse (1 / 0 / "" unknown) and, for a
// chronic alert, the annotation remedy.alert_history (a short text for the diagnoser and the report). Used at intake
// (ordering, holding) and as context; never a reason to drop an incident.
package alerthistory

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/alertrule"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

const (
	LabelFiringFrac = "remedy_alert_firing_frac"
	LabelChronic    = "remedy_alert_chronic"
	LabelWorse      = "remedy_alert_worse"
	Annotation      = "remedy.alert_history"
)

// Querier: instant queries (prometheus.Source).
type Querier interface {
	Query(ctx context.Context, q port.Query) (port.Result, error)
}

// Provider: see the package doc.
type Provider struct {
	Q       Querier
	Rules   alertrule.Lister // optional: the rule expression for "worse"
	Window  time.Duration    // default 6h
	Gap     time.Duration    // default 15m: the window ends this long before the start
	Chronic float64          // default 0.5
	Step    float64          // default 2
	Now     func() time.Time
}

var labelNameRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func quote(v string) string { return strconv.Quote(v) }

// selector: the alert's identity as label matchers (alertstate left out).
func selector(l map[string]string) (string, []string) {
	keys := make([]string, 0, len(l))
	for k := range l {
		if k != "alertstate" && labelNameRe.MatchString(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var ms []string
	for _, k := range keys {
		ms = append(ms, k+"="+quote(l[k]))
	}
	return strings.Join(ms, ","), keys
}

func (p *Provider) defaults() (time.Duration, time.Duration, float64, float64) {
	w, g, c, st := p.Window, p.Gap, p.Chronic, p.Step
	if w <= 0 {
		w = 6 * time.Hour
	}
	if g <= 0 {
		g = 15 * time.Minute
	}
	if c <= 0 {
		c = 0.5
	}
	if st <= 1 {
		st = 2
	}
	return w, g, c, st
}

func (p *Provider) value(ctx context.Context, expr string, at time.Time) (float64, bool, error) {
	r, err := p.Q.Query(ctx, port.Query{Source: "prometheus", Expr: expr, At: at})
	if err != nil {
		return 0, false, err
	}
	if r.Value == nil {
		return 0, false, nil
	}
	return *r.Value, true, nil
}

// Enrich implements port.ContextProvider (alerts only).
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	name := s.Labels["alertname"]
	if name == "" || s.Source != "prometheus-alerts" || s.StartsAt.IsZero() {
		return nil
	}
	window, gap, chronicAt, step := p.defaults()
	sel, keys := selector(s.Labels)
	end := s.StartsAt.Add(-gap)
	firing := fmt.Sprintf(`ALERTS{%s,alertstate="firing"}`, sel)
	frac, ok, err := p.value(ctx, fmt.Sprintf(`avg_over_time((max(%s) or vector(0))[%s:1m])`, firing, promDur(window)), end)
	if err != nil {
		return fmt.Errorf("alert history: %w", err)
	}
	if !ok {
		frac = 0
	}
	chronic := frac >= chronicAt
	worse := ""
	if chronic && p.Rules != nil {
		worse = p.worse(ctx, s, firing, keys, window, end, step)
	}
	l := make(map[string]string, len(s.Target.Labels)+3)
	for k, v := range s.Target.Labels {
		l[k] = v
	}
	l[LabelFiringFrac] = strconv.FormatFloat(frac, 'f', 2, 64)
	l[LabelChronic] = map[bool]string{true: "1", false: "0"}[chronic]
	l[LabelWorse] = worse
	s.Target.Labels = l
	if chronic {
		ann := make(map[string]string, len(s.Annotations)+1)
		for k, v := range s.Annotations {
			ann[k] = v
		}
		ann[Annotation] = Text(frac, window, worse)
		s.Annotations = ann
	}
	return nil
}

// worse: "1" when the rule's expression for this alert's series now is ≥ step × its median while firing in the
// window, "0" when not, "" when it can not be told (no rule, no value).
func (p *Provider) worse(ctx context.Context, s *contract.Symptom, firing string, keys []string, window time.Duration, end time.Time, step float64) string {
	rs, err := p.Rules.AlertRules(ctx)
	if err != nil {
		return ""
	}
	m, _ := alertrule.Match(rs, s.Labels["alertname"], s.Labels)
	if len(m) != 1 {
		return ""
	}
	var on []string
	for _, k := range keys {
		if _, static := m[0].Labels[k]; k != "alertname" && !static {
			on = append(on, k)
		}
	}
	series := fmt.Sprintf(`max((%s) and on(%s) %s)`, m[0].Query, strings.Join(on, ","), firing)
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	cur, ok1, err1 := p.value(ctx, series, now)
	base, ok2, err2 := p.value(ctx, fmt.Sprintf(`quantile_over_time(0.5, (%s)[%s:1m])`, series, promDur(window)), end)
	if err1 != nil || err2 != nil || !ok1 || !ok2 || base <= 0 {
		return ""
	}
	if cur >= step*base {
		return "1"
	}
	return "0"
}

// Text: the history line for the diagnoser and the report.
func Text(frac float64, window time.Duration, worse string) string {
	t := fmt.Sprintf("This alert was already firing %.0f%% of the %s before this incident started: a chronic, pre-existing alert.", frac*100, promDur(window))
	switch worse {
	case "1":
		t += " Its value is now clearly higher than its usual level while firing (step change): treat it as a real signal."
	case "0":
		t += " Its value is not higher than its usual level: likely background noise, a weak root candidate — look for a cause that started with this incident."
	default:
		t += " Whether it got worse could not be told."
	}
	return t
}

// Weak: a chronic alert that did not get worse (labels from Enrich).
func Weak(l map[string]string) bool { return l[LabelChronic] == "1" && l[LabelWorse] != "1" }

func promDur(d time.Duration) string {
	if d%time.Hour == 0 {
		return strconv.Itoa(int(d/time.Hour)) + "h"
	}
	return strconv.Itoa(int(d/time.Minute)) + "m"
}
