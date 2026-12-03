// Package alertrule: a port.ContextProvider that tells the diagnoser what an alert means. An alert
// carries only labels; the rule behind it (its PromQL expression, `for`, annotations) says which
// metric and selector are being judged — e.g. SLOMetricAbsent is absent(<the SLI selector>), so the
// question is which part of that selector stopped matching. The provider reads the alerting rules
// (read-only GET /api/v1/rules, cached) and puts the rules that can have produced the symptom into
// the annotation remedy.alert_rule as text.
package alertrule

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// Annotation: where the rule text goes (rendered as its own document for the AI diagnoser).
const Annotation = "remedy.alert_rule"

// DefaultTTL: how long the rule list is reused.
const DefaultTTL = 5 * time.Minute

// maxRules: candidates kept when several rules can have produced the alert.
const maxRules = 3

// maxExpr: characters of one expression kept.
const maxExpr = 1500

// Lister: the rules API (prometheus.Source).
type Lister interface {
	AlertRules(ctx context.Context) ([]prometheus.AlertRule, error)
}

// Provider: see the package doc.
type Provider struct {
	Src Lister
	TTL time.Duration
	Now func() time.Time

	mu    sync.Mutex
	at    time.Time
	rules []prometheus.AlertRule
}

// New returns a provider over src.
func New(src Lister) *Provider { return &Provider{Src: src} }

func (p *Provider) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Provider) list(ctx context.Context) ([]prometheus.AlertRule, error) {
	ttl := p.TTL
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rules != nil && p.now().Sub(p.at) < ttl {
		return p.rules, nil
	}
	rs, err := p.Src.AlertRules(ctx)
	if err != nil {
		return nil, err
	}
	if rs == nil {
		rs = []prometheus.AlertRule{}
	}
	p.rules, p.at = rs, p.now()
	return rs, nil
}

// Enrich adds the rule text for alerts (symptoms with an alertname label). No matching rule: no change.
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	name := s.Labels["alertname"]
	if name == "" {
		return nil
	}
	rs, err := p.list(ctx)
	if err != nil {
		return fmt.Errorf("alert rules: %w", err)
	}
	m, more := Match(rs, name, s.Labels)
	if len(m) == 0 {
		return nil
	}
	ann := make(map[string]string, len(s.Annotations)+1)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	ann[Annotation] = Render(m, more)
	s.Annotations = ann
	return nil
}

// Match: the rules named name whose static labels all agree with the alert's labels, best first. With
// several (one rule per SLO, per namespace, …), those whose expression mentions the most of the alert's
// label values win; ties keep the rule file order. more = candidates left out.
func Match(rs []prometheus.AlertRule, name string, labels map[string]string) ([]prometheus.AlertRule, int) {
	type cand struct {
		r     prometheus.AlertRule
		score int
		i     int
	}
	var cs []cand
	for i, r := range rs {
		if r.Name != name {
			continue
		}
		ok := true
		for k, v := range r.Labels {
			if lv, has := labels[k]; has && lv != v {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		score := 0
		for k, v := range labels {
			if k == "alertname" || k == "severity" || v == "" {
				continue
			}
			if strings.Contains(r.Query, `"`+v+`"`) {
				score++
			}
		}
		cs = append(cs, cand{r, score, i})
	}
	if len(cs) == 0 {
		return nil, 0
	}
	sort.SliceStable(cs, func(a, b int) bool { return cs[a].score > cs[b].score })
	best := cs[0].score
	var out []prometheus.AlertRule
	for _, c := range cs {
		if c.score < best {
			break
		}
		out = append(out, c.r)
	}
	more := 0
	if len(out) > maxRules {
		more = len(out) - maxRules
		out = out[:maxRules]
	}
	return out, more
}

// Render: the rules as text for the diagnoser.
func Render(rs []prometheus.AlertRule, more int) string {
	var b strings.Builder
	if len(rs) > 1 {
		fmt.Fprintf(&b, "%d alerting rules with this name match the alert's labels; one of them fired:\n", len(rs)+more)
	}
	for i, r := range rs {
		if i > 0 {
			b.WriteString("---\n")
		}
		q := r.Query
		if len(q) > maxExpr {
			q = q[:maxExpr] + "…"
		}
		fmt.Fprintf(&b, "rule: %s (group %s)\nexpr: %s\n", r.Name, r.Group, q)
		if d := r.For(); d > 0 {
			fmt.Fprintf(&b, "for: %s\n", d)
		}
		writeMap(&b, "labels", r.Labels)
		writeMap(&b, "annotations", r.Annotations)
	}
	if more > 0 {
		fmt.Fprintf(&b, "(%d more rules like these left out)\n", more)
	}
	return b.String()
}

func writeMap(b *strings.Builder, title string, m map[string]string) {
	if len(m) == 0 {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(b, "%s:", title)
	for _, k := range keys {
		v := m[k]
		if len(v) > 300 {
			v = v[:300] + "…"
		}
		fmt.Fprintf(b, " %s=%q", k, v)
	}
	b.WriteString("\n")
}
