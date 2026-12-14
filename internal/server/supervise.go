package server

// Supervision of the loop's plugin calls (internal/supervise, design §6.28): context providers and scanners run
// supervised, and every incident's step (diagnose, propose, PR poll, verify, closing) runs behind a safety net, so a
// panic in any plugin it reaches costs that incident's step, never the pass or the process.

import (
	"context"
	"reflect"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/supervise"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

// guard: fn behind the safety net (a panic → an error of the report, recorded in the trace of ctx).
func guard(ctx context.Context, r *Report, name string, fn func()) {
	defer supervise.Recover(ctx, supervise.Incident, name, r.fail)
	fn()
}

// enrich: one context provider, supervised, on a copy of the symptom (an abandoned provider writes only its copy). A
// fault drops what it did; an ordinary error keeps it ("diagnose with what we have", as before).
func (s *Server) enrich(ctx context.Context, p port.ContextProvider, sy *contract.Symptom) error {
	type enriched struct {
		sy    contract.Symptom
		given [3]map[string]string // the copies handed to the provider
	}
	res, err := supervise.Call(ctx, supervise.Context, trace.ProviderName(p), s.o.Timeouts.Of(supervise.Context),
		func(ctx context.Context) (enriched, error) {
			cp := *sy
			cp.Labels, cp.Annotations, cp.Target.Labels = clone(sy.Labels), clone(sy.Annotations), clone(sy.Target.Labels)
			given := [3]map[string]string{cp.Labels, cp.Annotations, cp.Target.Labels}
			err := p.Enrich(ctx, &cp)
			return enriched{cp, given}, err
		})
	if supervise.IsFault(err) {
		return err
	}
	// a map the provider changed in place is written back into the original (which the incident shares, as before);
	// a map it replaced is taken as it is
	inPlace := func(orig, given, got map[string]string) map[string]string {
		if orig == nil || got == nil || reflect.ValueOf(given).UnsafePointer() != reflect.ValueOf(got).UnsafePointer() {
			return got
		}
		clear(orig)
		for k, v := range got {
			orig[k] = v
		}
		return orig
	}
	out := res.sy
	out.Labels = inPlace(sy.Labels, res.given[0], out.Labels)
	out.Annotations = inPlace(sy.Annotations, res.given[1], out.Annotations)
	out.Target.Labels = inPlace(sy.Target.Labels, res.given[2], out.Target.Labels)
	*sy = out
	return err
}

func clone(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// scan: one scanner, supervised (a crash or overrun is an error of that scanner).
func (s *Server) scan(ctx context.Context, scn intake.Scanner, now time.Time) ([]contract.Symptom, error) {
	return supervise.Call(ctx, supervise.Scan, scn.Name(), s.o.Timeouts.Of(supervise.Scan), func(ctx context.Context) ([]contract.Symptom, error) {
		return scn.Scan(ctx, now)
	})
}
