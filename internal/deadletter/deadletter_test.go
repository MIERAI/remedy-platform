package deadletter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/supervise"
)

var t0 = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

func inc(state string) port.Incident {
	return port.Incident{ID: "inc-1", State: state, Symptom: contract.Symptom{Labels: map[string]string{"alertname": "A"},
		Annotations: map[string]string{"summary": "s"}}}
}

func TestFailedCountsAndParks(t *testing.T) {
	p := &Policy{MaxFailures: 3, Window: time.Hour}
	in := inc(admission.StateDiagnosing)
	orig := in.Symptom.Annotations
	for i := 1; i <= 3; i++ {
		w, park, n := p.Failed(in, errors.New("boom"), t0.Add(time.Duration(i)*time.Minute))
		if w == nil || n != i || (park != "") != (i == 3) {
			t.Fatalf("failure %d: write %v, park %q, n %d", i, w != nil, park, n)
		}
		in = *w
	}
	if len(orig) != 1 {
		t.Errorf("the stored map was changed in place: %v", orig)
	}
	if in.Symptom.Annotations[admission.AnnotationDeadLetter] != "diagnose:error" || !admission.DeadLettered(in) {
		t.Errorf("mark %v", in.Symptom.Annotations)
	}
	f := Of(in)
	if f.Count != 3 || !f.First.Equal(t0.Add(time.Minute)) || !f.Last.Equal(t0.Add(3*time.Minute)) || f.Error != "boom" {
		t.Errorf("failures %+v", f)
	}
	// parked: not counted again
	if w, park, _ := p.Failed(in, errors.New("boom"), t0.Add(time.Hour)); w != nil || park != "" {
		t.Error("a parked incident counted again")
	}
	var m strings.Builder
	if err := p.WriteMetrics(&m); err != nil || !strings.Contains(m.String(), `remedy_dead_letters_total{step="diagnose",cause="error"} 1`) {
		t.Errorf("metrics %v\n%s", err, m.String())
	}
}

func TestFailedRuns(t *testing.T) {
	p := &Policy{MaxFailures: 3, Window: time.Hour}
	in := inc(admission.StateDiagnosing)
	w, _, _ := p.Failed(in, errors.New("x"), t0)
	w, _, _ = p.Failed(*w, errors.New("x"), t0.Add(time.Minute))
	// past the window: a new run
	w2, _, n := p.Failed(*w, errors.New("x"), t0.Add(2*time.Hour))
	if n != 1 || !Of(*w2).First.Equal(t0.Add(2*time.Hour)) {
		t.Errorf("window: n %d, %+v", n, Of(*w2))
	}
	// another step: a new run
	w.State = admission.StateProposed
	if w3, _, n := p.Failed(*w, errors.New("x"), t0.Add(2*time.Minute)); n != 1 || Of(*w3).Step != StepPropose {
		t.Errorf("step: n %d, %+v", n, Of(*w3))
	}
	// defaults
	d := &Policy{}
	in = inc(admission.StateVerifying)
	for i := range DefaultMaxFailures {
		var park string
		var wp *port.Incident
		wp, park, _ = d.Failed(in, errors.New("x"), t0.Add(time.Duration(i)*time.Minute))
		in = *wp
		if (park != "") != (i == DefaultMaxFailures-1) {
			t.Fatalf("default: failure %d park %q", i+1, park)
		}
	}
}

func TestStepsAndCauses(t *testing.T) {
	for state, step := range map[string]string{admission.StateOpen: StepDiagnose, admission.StateDiagnosing: StepDiagnose,
		admission.StateDiagnosed: StepPropose, admission.StateProposed: StepPropose, admission.StatePROpen: StepForge,
		admission.StateMerged: StepVerify, admission.StateVerifying: StepVerify, admission.StateReportOnly: "",
		admission.StateResolved: "", admission.StateNoFix: "", admission.StateRejected: ""} {
		if got := stepOf(state); got != step {
			t.Errorf("%s: step %q, want %q", state, got, step)
		}
		w, _, _ := (&Policy{}).Failed(inc(state), errors.New("x"), t0)
		if (w != nil) != (step != "") {
			t.Errorf("%s: counted %v", state, w != nil)
		}
	}
	for err, cause := range map[error]string{
		errors.New("x"):                                             CauseError,
		&supervise.Fault{Cause: supervise.Panic}:                    CausePanic,
		&supervise.Fault{Cause: supervise.Timeout}:                  CauseTimeout,
		&supervise.Fault{Cause: supervise.Cancelled}:                CauseCancelled,
		fmt.Errorf("model: %w", context.DeadlineExceeded):           CauseCancelled,
		fmt.Errorf("wrapped: %w", &supervise.Fault{Cause: "panic"}): CausePanic,
	} {
		if got := causeOf(err); got != cause {
			t.Errorf("%v: %s, want %s", err, got, cause)
		}
	}
}

func TestSummaryBoundedAndRedacted(t *testing.T) {
	long := errors.New("POST https://u:hunter2@llm.example/v1: " + strings.Repeat("é", 300))
	s := summary(long)
	if len(s) > ErrorMax || strings.Contains(s, "hunter2") || !strings.HasPrefix(s, "POST https://u:") {
		t.Errorf("summary %d bytes: %q", len(s), s)
	}
	if !strings.HasSuffix(s, "é") && !strings.HasSuffix(s, ": ") {
		t.Errorf("cut inside a rune: %q", s[len(s)-4:])
	}
}

func TestList(t *testing.T) {
	p := &Policy{MaxFailures: 1}
	a, _, _ := p.Failed(inc(admission.StateDiagnosing), errors.New("a"), t0)
	b := inc(admission.StatePROpen)
	b.ID = "inc-2"
	bw, _, _ := p.Failed(b, errors.New("b"), t0.Add(time.Hour))
	bw.State = admission.StateResolved // closed when its alert cleared: still listed
	es := List([]port.Incident{*a, inc(admission.StateReportOnly), *bw})
	if len(es) != 2 || es[0].Incident != "inc-2" || es[0].Parked != "forge:error" || es[1].Failures.Count != 1 || es[0].Alert != "A" {
		t.Errorf("list %+v", es)
	}
	var nilP *Policy
	if err := nilP.WriteMetrics(&strings.Builder{}); err != nil {
		t.Error(err)
	}
}
