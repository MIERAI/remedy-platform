package intake

import (
	"context"
	"math"
	"sort"
	"strings"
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
	// DeadLetters: optional (switch dead_letter; nil = off): unmapped alerts are counted.
	DeadLetters *DeadLetters
}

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
