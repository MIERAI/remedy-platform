package traces

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Annotation: the hop summary document (AI document "traces").
const Annotation = "remedy.traces"

// Provider: a port.ContextProvider writing the hop summary of the symptom's service's failing requests.
type Provider struct {
	S *Source
}

// Enrich implements port.ContextProvider (k8s workloads / named services; nothing when there are no traces).
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	svc := s.Target.Name
	if svc == "" || !regexpSvc.MatchString(svc) {
		return nil
	}
	end := contract.EvalAt(*s)
	if end.IsZero() {
		end = time.Now()
		if p.S.Now != nil {
			end = p.S.Now()
		}
	}
	w, limit := p.S.Window, p.S.Limit
	if w <= 0 {
		w = 5 * time.Minute
	}
	if limit <= 0 {
		limit = 200
	}
	ts, err := p.S.B.Find(ctx, svc, end.Add(-w), end, limit)
	if err != nil {
		return fmt.Errorf("traces: %w", err)
	}
	text := Summary(ts, svc, w)
	ann := make(map[string]string, len(s.Annotations)+1)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	ann[Annotation] = text
	s.Annotations = ann
	return nil
}

var regexpSvc = regexp.MustCompile(`^` + svcRe + `$`)

// Hop: one caller → callee edge over failing requests.
type Hop struct {
	From, To string
	Calls    int
	P95      float64
	Errors   int
}

// Summary: the hops of the service's failing requests (an error anywhere, or the slowest 10%), ranked by errors then
// p95, top 5, as text for the diagnoser.
func Summary(ts []Trace, svc string, w time.Duration) string {
	if len(ts) == 0 {
		return fmt.Sprintf("No traces of %s in the last %s (no data — not evidence that nothing fails).", svc, w)
	}
	type tr struct {
		t   Trace
		dur float64
		bad bool
	}
	var all []tr
	for _, t := range ts {
		x := tr{t: t}
		for _, sp := range t {
			x.bad = x.bad || sp.Error
			if sp.Service == svc && sp.Duration.Seconds() > x.dur {
				x.dur = sp.Duration.Seconds()
			}
		}
		all = append(all, x)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].dur > all[j].dur })
	slow := max(len(all)/10, 1)
	var failing []Trace
	for i, x := range all {
		if x.bad || i < slow {
			failing = append(failing, x.t)
		}
	}
	hops := map[[2]string]*struct {
		durs []float64
		errs int
	}{}
	for _, t := range failing {
		byID := map[string]Span{}
		for _, sp := range t {
			byID[sp.ID] = sp
		}
		for _, sp := range t {
			p, ok := byID[sp.Parent]
			if !ok || p.Service == sp.Service {
				continue
			}
			k := [2]string{p.Service, sp.Service}
			h := hops[k]
			if h == nil {
				h = &struct {
					durs []float64
					errs int
				}{}
				hops[k] = h
			}
			h.durs = append(h.durs, sp.Duration.Seconds())
			if sp.Error {
				h.errs++
			}
		}
	}
	var hs []Hop
	for k, h := range hops {
		sort.Float64s(h.durs)
		i := int(0.95*float64(len(h.durs)+1)) - 1
		hs = append(hs, Hop{From: k[0], To: k[1], Calls: len(h.durs), P95: h.durs[min(max(i, 0), len(h.durs)-1)], Errors: h.errs})
	}
	sort.Slice(hs, func(i, j int) bool {
		if hs[i].Errors != hs[j].Errors {
			return hs[i].Errors > hs[j].Errors
		}
		if hs[i].P95 != hs[j].P95 {
			return hs[i].P95 > hs[j].P95
		}
		return hs[i].From+hs[i].To < hs[j].From+hs[j].To
	})
	var b strings.Builder
	fmt.Fprintf(&b, "Traces of %s, last %s: %d traces, %d failing (an error anywhere, or the slowest 10%%). Hops of the failing requests "+
		"(caller -> callee: calls, p95 seconds, errors); query traces:<caller>-><callee>:p95|error_ratio|calls or traces:<service>:… to claim:\n",
		svc, w, len(ts), len(failing))
	if len(hs) == 0 {
		b.WriteString("  (no cross-service hops)\n")
	}
	for i, h := range hs {
		if i == 5 {
			break
		}
		fmt.Fprintf(&b, "  %s -> %s: %d calls, p95 %.3fs, %d errors\n", h.From, h.To, h.Calls, h.P95, h.Errors)
	}
	return b.String()
}
