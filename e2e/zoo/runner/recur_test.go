package main

import (
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/server"
)

func recurScenario(rounds int) *Scenario {
	s := &Scenario{Inject: struct {
		How    string        `yaml:"how"`
		Steps  []Step        `yaml:"steps"`
		Verify *InjectVerify `yaml:"verify,omitempty"`
	}{Steps: []Step{{Kubectl: []string{"get", "pods"}}}}}
	s.Recur = &Recur{After: Dur(30 * time.Second)}
	for range rounds {
		s.Recur.Rounds = append(s.Recur.Rounds, RecurRound{})
	}
	return s
}

func incs(states ...string) []port.Incident {
	var out []port.Incident
	for _, st := range states {
		out = append(out, port.Incident{State: st})
	}
	return out
}

// A round is due only once the scene is fixed (all terminal, one more resolved than when the fault last went in) and
// `after` has passed; while it is due, or just went in and its incident has not appeared, the run must not end; a
// report-only ending (the platform stopped) never makes a round due; after the last round nothing is due.
func TestRecurrerPoll(t *testing.T) {
	rc := &recurrer{s: recurScenario(2)}
	t0 := time.Now()
	detect := 10 * time.Minute
	if due, pending := rc.poll(t0, incs(server.StatePROpen), false, t0, detect); due || pending {
		t.Fatal("not fixed yet: due")
	}
	if due, pending := rc.poll(t0, incs(server.StateResolved), true, t0, detect); due || !pending {
		t.Fatalf("fixed just now: due %v pending %v", due, pending)
	}
	if due, _ := rc.poll(t0.Add(31*time.Second), incs(server.StateResolved), true, t0, detect); !due {
		t.Fatal("fixed for 31s: not due")
	}
	// the round went in (as runner.recur does)
	rc.done, rc.resolvedAt, rc.fixedSince, rc.lastAt = 1, 1, time.Time{}, t0.Add(31*time.Second)
	if due, pending := rc.poll(t0.Add(40*time.Second), incs(server.StateResolved), true, t0, detect); due || !pending {
		t.Fatalf("round in, no new incident yet: due %v pending %v", due, pending)
	}
	// the new incident is stopped by the platform: report only, nothing more is due, the run may end
	newAt := t0.Add(2 * time.Minute)
	if due, pending := rc.poll(t0.Add(5*time.Minute), incs(server.StateResolved, server.StateReportOnly), true, newAt, detect); due || pending {
		t.Fatalf("stopped by the platform: due %v pending %v", due, pending)
	}
	// resolved again: the second round
	if due, _ := rc.poll(t0.Add(6*time.Minute), incs(server.StateResolved, server.StateResolved), true, newAt, detect); due {
		t.Fatal("due before after")
	}
	if due, _ := rc.poll(t0.Add(7*time.Minute), incs(server.StateResolved, server.StateResolved), true, newAt, detect); !due {
		t.Fatal("second round not due")
	}
	rc.done = 2
	if due, pending := rc.poll(t0.Add(8*time.Minute), incs(server.StateResolved, server.StateResolved, server.StateResolved), true, t0.Add(9*time.Minute), detect); due || pending {
		t.Fatal("after the last round: due")
	}
	// a round's detect window passed without an incident: the run may end
	rc = &recurrer{s: recurScenario(1), done: 1, lastAt: t0}
	if _, pending := rc.poll(t0.Add(11*time.Minute), nil, true, t0.Add(-time.Minute), detect); pending {
		t.Fatal("pending past the detect window")
	}
	var none *recurrer
	if due, pending := none.poll(t0, nil, true, t0, detect); due || pending {
		t.Fatal("nil recurrer")
	}
}

func TestRecurCheck(t *testing.T) {
	s := recurScenario(1)
	s.Counterfactual = &Counterfactual{Steps: []Step{{Kubectl: []string{"get", "pods"}}}}
	if err := s.Recur.check(s); err != nil {
		t.Fatal(err)
	}
	if got := s.recurSteps(0); len(got) != 1 || got[0].Kubectl[1] != "pods" {
		t.Fatalf("default steps %+v", got)
	}
	for name, mut := range map[string]func(*Scenario){
		"no rounds": func(s *Scenario) { s.Recur.Rounds = nil },
		"control":   func(s *Scenario) { s.Control = true },
		"bad step":  func(s *Scenario) { s.Recur.Rounds[0].Steps = []Step{{}} },
		"no counterfactual": func(s *Scenario) {
			s.Counterfactual, s.Witness = nil, []Witness{{Kubectl: []string{"get"}, Contains: "x"}}
		},
	} {
		s := recurScenario(1)
		s.Counterfactual = &Counterfactual{Steps: []Step{{Kubectl: []string{"get", "pods"}}}}
		mut(s)
		if err := s.Recur.check(s); err == nil || !strings.Contains(err.Error(), "recur") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
