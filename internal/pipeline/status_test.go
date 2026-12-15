package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/supervise"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

// statusRun: stages under a Status hook that gives each stage's conclusion (by its diagnosis id) the status in st;
// the outcome and the shadow events.
func statusRun(t *testing.T, st map[string]string, stages ...Stage) (Outcome, []*trace.Shadow) {
	t.Helper()
	var events []trace.Event
	tr := &trace.Tracer{Sink: func(e trace.Event) { events = append(events, e) }}
	ctx, rec := tr.Begin(context.Background(), port.Incident{ID: "i"}, time.Time{}, true)
	status := func(d contract.Diagnosis) (string, string) { return d.ID + "@1", st[d.ID] }
	o, err := RunWith(ctx, stages, Input{}, nil, Options{Status: status})
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.End(trace.Decision{}); err != nil {
		t.Fatal(err)
	}
	var sh []*trace.Shadow
	for _, e := range events {
		if e.Shadow != nil {
			sh = append(sh, e.Shadow)
		}
	}
	return o, sh
}

// Shadow: the stage abstains (its reason names the entry and shadow), the next one concludes, the conclusion it would
// have given is one shadow event. Demoted: it abstains, nothing traced. Active: unchanged.
func TestStatusShadowDemoted(t *testing.T) {
	o, sh := statusRun(t, map[string]string{"a": EntryShadow}, concludes("a"), concludes("b"))
	if o.Winner == nil || o.Winner.Name() != "b" || steps(o) != "a:abstained,b:concluded" ||
		!strings.Contains(strings.Join(o.Reasons(), " "), "a@1") || !strings.Contains(strings.Join(o.Reasons(), " "), "shadow") ||
		len(sh) != 1 || sh[0].Stage != "a" || sh[0].Entry != "a@1" || sh[0].Verdict == nil || sh[0].Verdict.Conclusion == nil {
		t.Fatalf("shadow: %s %v %+v", steps(o), o.Reasons(), sh)
	}
	o, sh = statusRun(t, map[string]string{"a": EntryDemoted}, concludes("a"))
	if o.Winner != nil || steps(o) != "a:abstained" || len(sh) != 0 || !strings.Contains(strings.Join(o.Reasons(), " "), "a@1") {
		t.Fatalf("demoted: %s %v %+v", steps(o), o.Reasons(), sh)
	}
	o, sh = statusRun(t, map[string]string{"a": "active"}, concludes("a"))
	if o.Winner == nil || o.Winner.Name() != "a" || len(sh) != 0 {
		t.Fatalf("active: %s %+v", steps(o), sh)
	}
}

// The model stage (kind ai) is never judged by status, even when the hook would call its conclusion shadow.
func TestStatusModelUnaffected(t *testing.T) {
	p := Policy{Kind: supervise.AI}
	model := supervised{fake{name: "model", run: func(context.Context) (Result, error) {
		return Conclude(contract.Diagnosis{ID: "model", Conclusion: &contract.Conclusion{}}), nil
	}, pol: &p}}
	o, sh := statusRun(t, map[string]string{"model": EntryShadow}, model)
	if o.Winner == nil || o.Winner.Name() != "model" || len(sh) != 0 {
		t.Fatalf("model: %s %+v", steps(o), sh)
	}
}
