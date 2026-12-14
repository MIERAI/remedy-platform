package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/supervise"
)

type fake struct {
	name string
	run  func(context.Context) (Result, error)
	pol  *Policy
}

func (f fake) Name() string { return f.name }
func (f fake) Run(ctx context.Context, _ Input) (Result, error) {
	return f.run(ctx)
}

type supervised struct{ fake }

func (s supervised) Supervision() Policy { return *s.pol }

func abstains(name string, why ...string) Stage {
	return fake{name: name, run: func(context.Context) (Result, error) { return Abstain(why...), nil }}
}

func concludes(name string) Stage {
	return fake{name: name, run: func(context.Context) (Result, error) {
		return Conclude(contract.Diagnosis{ID: name, Conclusion: &contract.Conclusion{Confidence: 0.7}}), nil
	}}
}

func panics(name string, p Policy) Stage {
	return supervised{fake{name: name, run: func(context.Context) (Result, error) { panic("bug") }, pol: &p}}
}

func steps(o Outcome) string {
	var out []string
	for _, s := range o.Steps {
		out = append(out, s.Stage+":"+s.Outcome)
	}
	return strings.Join(out, ",")
}

// The chain: abstain → next, the first conclusion ends it, a fault abstains (with its reasons), an error ends it.
func TestRun(t *testing.T) {
	ctx := context.Background()
	o, err := Run(ctx, []Stage{abstains("a", "why a"), panics("b", Policy{Kind: supervise.Stage, FaultReasons: func(f *supervise.Fault) []string { return []string{"b crashed"} }}),
		concludes("c"), concludes("d")}, Input{}, nil)
	if err != nil || o.Winner == nil || o.Winner.Name() != "c" || steps(o) != "a:abstained,b:fault,c:concluded" || o.Result.Confidence != 0.7 {
		t.Fatalf("%s %+v %v", steps(o), o, err)
	}
	if got := strings.Join(o.Reasons(), "|"); got != "why a|b crashed" {
		t.Fatalf("reasons %q", got)
	}
	o, err = Run(ctx, []Stage{abstains("a"), abstains("b")}, Input{}, nil)
	if err != nil || o.Winner != nil || steps(o) != "a:abstained,b:abstained" {
		t.Fatalf("all abstain: %s %v", steps(o), err)
	}
	boom := errors.New("query failed")
	failing := supervised{fake{name: "e", run: func(context.Context) (Result, error) { return Result{}, boom }, pol: &Policy{Kind: supervise.Stage,
		Err: func(err error) error { return errors.New("wrapped: " + err.Error()) }}}}
	o, err = Run(ctx, []Stage{failing, concludes("never")}, Input{}, nil)
	if err == nil || err.Error() != "wrapped: query failed" || steps(o) != "e:error" {
		t.Fatalf("error: %s %v", steps(o), err)
	}
	o, err = Run(ctx, []Stage{panics("r", Policy{Kind: supervise.Rules, FaultEnds: true}), concludes("never")}, Input{}, nil)
	if !supervise.IsFault(err) || steps(o) != "r:error" {
		t.Fatalf("fault ends: %s %v", steps(o), err)
	}
}

// A hung stage abstains at its bound; a detached stage outlives the pass's cancellation; the pass's own cancellation
// of an attached stage is an error.
func TestRunBoundsAndCancellation(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	hang := fake{name: "hang", run: func(ctx context.Context) (Result, error) { <-release; return Result{}, nil }}
	o, err := Run(context.Background(), []Stage{hang, concludes("next")}, Input{}, supervise.Timeouts{supervise.Stage: 10 * time.Millisecond})
	if err != nil || steps(o) != "hang:fault,next:concluded" {
		t.Fatalf("hung: %s %v", steps(o), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	slow := func(ctx context.Context) (Result, error) {
		time.Sleep(20 * time.Millisecond)
		return Conclude(contract.Diagnosis{ID: "late"}), nil
	}
	det := supervised{fake{name: "det", run: slow, pol: &Policy{Kind: supervise.Stage, Detached: true}}}
	if o, err := Run(ctx, []Stage{det}, Input{}, nil); err != nil || o.Winner == nil {
		t.Fatalf("detached: %s %v", steps(o), err)
	}
	att := fake{name: "att", run: func(ctx context.Context) (Result, error) { <-ctx.Done(); return Result{}, ctx.Err() }}
	if _, err := Run(ctx, []Stage{att, concludes("never")}, Input{}, nil); err == nil {
		t.Fatal("cancelled pass: no error")
	}
}

// Each stage sees the steps before it.
func TestRunPrior(t *testing.T) {
	var seen []Step
	look := fakeIn{name: "look", f: func(in Input) { seen = in.Prior }}
	if _, err := Run(context.Background(), []Stage{abstains("a", "x"), look}, Input{}, nil); err != nil || len(seen) != 1 || seen[0].Stage != "a" {
		t.Fatalf("%+v %v", seen, err)
	}
}

type fakeIn struct {
	name string
	f    func(Input)
}

func (f fakeIn) Name() string { return f.name }
func (f fakeIn) Run(_ context.Context, in Input) (Result, error) {
	f.f(in)
	return Abstain(), nil
}

// Select: by name, in order; an unknown or repeated name is an error.
func TestSelect(t *testing.T) {
	avail := []Stage{concludes("a"), concludes("b")}
	got, err := Select([]string{"b", "a"}, avail)
	if err != nil || strings.Join(Names(got), ",") != "b,a" {
		t.Fatalf("%v %v", Names(got), err)
	}
	for _, order := range [][]string{{"a", "zzz"}, {"a", "a"}} {
		if _, err := Select(order, avail); err == nil {
			t.Errorf("%v: no error", order)
		}
	}
}
