package intake

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// Scanner: a periodic intake. Complete() = true means every Scan returns the full set of currently
// active symptoms of this scanner (so a fingerprint missing from a scan means the symptom went away).
type Scanner interface {
	Name() string
	Complete() bool
	Scan(ctx context.Context, now time.Time) ([]contract.Symptom, error)
}

// VectorQuerier: the part of the Prometheus source the alert scanner needs.
type VectorQuerier interface {
	Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error)
}

// Alerts polls ALERTS{alertstate="firing"} and maps the alerts to symptoms. StartsAt comes from
// ALERTS_FOR_STATE (the time the alert became active), falling back to the scan time.
type Alerts struct {
	Q      VectorQuerier
	Mapper *Mapper
	// Selector narrows the query, e.g. `alertname=~"FactoryHotKey.*|ErrorBudgetBurn"` (optional).
	Selector string
	// DeadLetters: optional (switch dead_letter; nil = off): unmapped alerts are counted, and so are alerts that fired
	// and cleared between two scans (one more query per scan, see unseen).
	DeadLetters *DeadLetters

	mu       sync.Mutex
	lastScan time.Time       // the previous successful scan (dead letters on)
	lastSeen map[string]bool // its firing series (labelKey)
}

// unseenWindowMax: the longest gap between two scans looked back over for alerts never seen (after an outage the
// look-back stays bounded).
const unseenWindowMax = time.Hour

func (a *Alerts) Name() string   { return "alerts" }
func (a *Alerts) Complete() bool { return true }

func (a *Alerts) Scan(ctx context.Context, now time.Time) ([]contract.Symptom, error) {
	sel := `alertstate="firing"`
	if a.Selector != "" {
		sel += "," + a.Selector
	}
	firing, err := a.Q.Vector(ctx, "ALERTS{"+sel+"}", now)
	if err != nil {
		return nil, err
	}
	if a.DeadLetters != nil {
		a.unseen(ctx, sel, firing, now)
	}
	if len(firing) == 0 {
		return nil, nil
	}
	since := map[string]time.Time{}
	fsel := ""
	if a.Selector != "" {
		fsel = "{" + a.Selector + "}"
	}
	if fs, err := a.Q.Vector(ctx, "ALERTS_FOR_STATE"+fsel, now); err == nil {
		for _, f := range fs {
			if f.Value > 0 && !math.IsNaN(f.Value) && !math.IsInf(f.Value, 0) {
				since[labelKey(f.Labels)] = time.Unix(int64(f.Value), 0).UTC()
			}
		}
	} // ALERTS_FOR_STATE missing (older Prometheus, no permission): StartsAt = now

	byFP := map[string]contract.Symptom{}
	for _, s := range firing {
		start, ok := since[labelKey(s.Labels)]
		if !ok {
			start = now.UTC().Truncate(time.Second)
		}
		sym, ok := a.Mapper.Symptom("prometheus-alerts", s.Labels, nil, start, nil)
		if !ok {
			if a.DeadLetters != nil && a.Mapper.Unmapped(s.Labels) {
				a.DeadLetters.Unmapped("prometheus-alerts", s.Labels, start)
			}
			continue
		}
		if prev, dup := byFP[sym.Fingerprint]; dup && !sym.StartsAt.Before(prev.StartsAt) {
			continue // several series of one problem (e.g. burn windows): keep the earliest
		}
		byFP[sym.Fingerprint] = sym
	}
	out := make([]contract.Symptom, 0, len(byFP))
	for _, s := range byFP {
		out = append(out, s)
	}
	sortSymptoms(out)
	return out, nil
}

// labelKey: the alert's identity as ALERTS and ALERTS_FOR_STATE share it (no __name__, no alertstate).
func labelKey(ls map[string]string) string {
	keys := make([]string, 0, len(ls))
	for k := range ls {
		if k == "__name__" || k == "alertstate" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(ls[k])
		b.WriteByte(0)
	}
	return b.String()
}

// unseen (dead letters on): the alerts that fired at some point since the previous scan but neither it nor this one
// saw — they started and cleared in between, so no incident and no record. One query per scan, over the gap:
// max_over_time(ALERTS{...}[gap]) at now, minus the series of the previous scan and of this one. The gaps of successive
// scans do not overlap, so an occurrence is counted once. Only alerts a rule maps count (what would have been an
// incident). A failed query only skips the count.
func (a *Alerts) unseen(ctx context.Context, sel string, firing []prometheus.Sample, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur := make(map[string]bool, len(firing))
	for _, s := range firing {
		cur[labelKey(s.Labels)] = true
	}
	prev, last := a.lastSeen, a.lastScan
	a.lastSeen, a.lastScan = cur, now
	gap := now.Sub(last)
	if last.IsZero() || gap <= 0 {
		return // the first scan: nothing to look back over
	}
	gap = min(gap, unseenWindowMax)
	ms := (gap + time.Millisecond - 1) / time.Millisecond
	within, err := a.Q.Vector(ctx, fmt.Sprintf("max_over_time(ALERTS{%s}[%dms])", sel, ms), now)
	if err != nil {
		return
	}
	for _, s := range within {
		k := labelKey(s.Labels)
		if cur[k] || prev[k] {
			continue
		}
		if _, ok := a.Mapper.Symptom("prometheus-alerts", s.Labels, nil, now, nil); ok {
			a.DeadLetters.Unseen(s.Labels)
		}
	}
}
