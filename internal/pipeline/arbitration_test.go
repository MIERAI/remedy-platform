package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/supervise"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

func dx(where, category, target string, confidence float64) contract.Diagnosis {
	d := contract.Diagnosis{ID: where + category + target, Conclusion: &contract.Conclusion{Where: where, Category: category, Confidence: confidence}}
	if target != "" {
		d.Target = &contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: target}
	}
	return d
}

func says(name string, d contract.Diagnosis, p *Policy) Stage {
	f := fake{name: name, run: func(context.Context) (Result, error) { return Conclude(d), nil }, pol: p}
	if p != nil {
		return supervised{f}
	}
	return f
}

// Compare: the place (Where when both state one, else Category) and the entity (the diagnosis's target, else the
// symptom's); confidence is not read; a missing conclusion is no opinion.
func TestCompare(t *testing.T) {
	sym := contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "api"}
	none := contract.Diagnosis{ID: "none"}
	for name, c := range map[string]struct {
		a, b contract.Diagnosis
		want string
	}{
		"same where and target":           {dx("runtime_config", "a", "db", 0.9), dx("runtime_config", "b", "db", 0.1), Agrees},
		"where differs":                   {dx("runtime_config", "a", "db", 0), dx("capacity", "a", "db", 0), Conflicts},
		"one where missing: category":     {dx("runtime_config", "a", "db", 0), dx("", "a", "db", 0), Agrees},
		"category differs, no where":      {dx("", "a", "db", 0), dx("", "b", "db", 0), Conflicts},
		"target differs":                  {dx("capacity", "a", "db", 0), dx("capacity", "a", "cache", 0), Conflicts},
		"symptom target equals explicit":  {dx("capacity", "a", "api", 0), dx("capacity", "a", "", 0), Agrees},
		"symptom target differs explicit": {dx("capacity", "a", "db", 0), dx("capacity", "a", "", 0), Conflicts},
		"no conclusion":                   {none, dx("capacity", "a", "db", 0), Concluded},
	} {
		if got := Compare(&c.a, &c.b, sym); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func outcomes(o Outcome) string { return steps(o) }

// First (the default): the first conclusion ends the chain; nothing after it runs.
func TestArbitrationFirst(t *testing.T) {
	ran := false
	late := fake{name: "late", run: func(context.Context) (Result, error) { ran = true; return Abstain(), nil }}
	o, err := RunWith(context.Background(), []Stage{says("a", dx("capacity", "x", "db", 0.7), nil), late}, Input{}, nil, Options{})
	if err != nil || ran || o.Conflict || o.Others != nil || outcomes(o) != "a:concluded" {
		t.Fatalf("%s %+v %v", outcomes(o), o, err)
	}
}

// Conservative: the later stages run; an agreeing one raises the confidence, a differing one makes it a conflict; the
// trace has an arbitration step.
func TestArbitrationConservative(t *testing.T) {
	var events []trace.Event
	tr := &trace.Tracer{Sink: func(e trace.Event) { events = append(events, e) }}
	ctx, rec := tr.Begin(context.Background(), port.Incident{ID: "i"}, time.Time{}, true)
	opt := Options{Mode: Conservative}
	o, err := RunWith(ctx, []Stage{says("a", dx("capacity", "x", "db", 0.7), nil), abstains("b", "no"),
		says("c", dx("capacity", "y", "db", 0.9), nil)}, Input{}, nil, opt)
	if err != nil || o.Conflict || o.Winner.Name() != "a" || o.Confidence != 0.9 || o.Result.Confidence != 0.7 ||
		outcomes(o) != "a:concluded,b:abstained,c:agrees" {
		t.Fatalf("agree: %s %+v %v", outcomes(o), o, err)
	}
	if err := rec.End(trace.Decision{}); err != nil {
		t.Fatal(err)
	}
	var last *trace.Step
	for _, e := range events {
		if e.Step != nil {
			last = e.Step
		}
	}
	if last == nil || last.Name != Arbitration || last.Outcome != Agreed {
		t.Fatalf("trace: %+v", events)
	}
	o, err = RunWith(context.Background(), []Stage{says("a", dx("capacity", "x", "db", 0.7), nil),
		says("c", dx("runtime_config", "y", "db", 0.9), nil)}, Input{}, nil, opt)
	if err != nil || !o.Conflict || o.Winner.Name() != "a" || len(o.Others) != 1 || o.Others[0].Compare != Conflicts ||
		outcomes(o) != "a:concluded,c:conflicts" {
		t.Fatalf("conflict: %s %+v %v", outcomes(o), o, err)
	}
}

// A Final stage's conclusion (the rules) ends the chain under the conservative arbitration too.
func TestArbitrationFinal(t *testing.T) {
	ran := false
	late := fake{name: "late", run: func(context.Context) (Result, error) { ran = true; return Abstain(), nil }}
	o, err := RunWith(context.Background(), []Stage{says("rules", dx("capacity", "x", "db", 1), &Policy{Kind: supervise.Rules, Final: true}), late},
		Input{}, nil, Options{Mode: Conservative})
	if err != nil || ran || o.Conflict || outcomes(o) != "rules:concluded" {
		t.Fatalf("%s %+v %v", outcomes(o), o, err)
	}
}

// The model is never called only to arbitrate, unless ArbitrateModel.
func TestArbitrationSkipsTheModel(t *testing.T) {
	calls := 0
	model := supervised{fake{name: "model", pol: &Policy{Kind: supervise.AI}, run: func(context.Context) (Result, error) {
		calls++
		return Conclude(dx("capacity", "z", "other", 0.5)), nil
	}}}
	stages := []Stage{says("a", dx("capacity", "x", "db", 0.7), nil), model}
	o, err := RunWith(context.Background(), stages, Input{}, nil, Options{Mode: Conservative})
	if err != nil || calls != 0 || o.Conflict || outcomes(o) != "a:concluded,model:skipped" {
		t.Fatalf("skipped: %s %+v %v", outcomes(o), o, err)
	}
	o, err = RunWith(context.Background(), stages, Input{}, nil, Options{Mode: Conservative, ArbitrateModel: true})
	if err != nil || calls != 1 || !o.Conflict || outcomes(o) != "a:concluded,model:conflicts" {
		t.Fatalf("arbitrate_model: %s %+v %v", outcomes(o), o, err)
	}
	// before any conclusion the model runs as always
	calls = 0
	if o, err = RunWith(context.Background(), []Stage{abstains("a"), model}, Input{}, nil, Options{Mode: Conservative}); err != nil || calls != 1 || o.Winner.Name() != "model" {
		t.Fatalf("model first conclusion: %s %v", outcomes(o), err)
	}
}
