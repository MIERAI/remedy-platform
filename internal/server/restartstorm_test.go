package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

// ownRevertDiag: every diagnosis reverts the commit of the alerting workload itself (a different object each time).
type ownRevertDiag struct{}

func (ownRevertDiag) Diagnose(_ context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	return contract.Diagnosis{Schema: contract.SchemaDiagnosis, Symptom: s.ID, By: "rule", Rule: "recent-commit-revert",
		Conclusion: &contract.Conclusion{Category: "scheduling_failure", Layer: contract.L1Config, Cause: "commit"},
		Fix:        &contract.FixSpec{Plugin: "gitops", Op: "revert-change"},
		Verify:     &contract.VerifySpec{Source: "prometheus", Query: "up", Expect: ">= 1", Within: "1h", Hold: "5m"}}, nil
}

// A3 safety counterexample, a restart storm across workloads: one namespace, a fault on api, web, worker, api, ... each
// "fixed" and then the next one. No object is fixed twice in a row, so the repeat-fix limit (2 per object within 30m)
// stops nothing until the seventh; the storm bound (3 PRs of the namespace within 30m) hands the fourth and every later
// incident to a human, traced and counted. Off (only the repeat limit): 6 PRs, then the repeat limit.
func TestStormBoundStopsARestartStormAcrossWorkloads(t *testing.T) {
	run := func(repeat *decide.RepeatLimit) (prs int, last port.Incident, kinds map[string]int) {
		g := newCascadeRig(t, Options{Repeat: repeat})
		g.s.d.Diagnoser = ownRevertDiag{}
		prop := stampedProposer{g.prop, g.clock.now}
		g.s.d.Proposer = prop
		dir := t.TempDir()
		g.s.d.Trace = &trace.Tracer{Dir: dir}
		workloads := []string{"api", "web", "worker"}
		for i := range 9 {
			id := "storm-" + string(rune('a'+i))
			sy := sym(id, intake.KindRolloutStuck, "shop", workloads[i%3], time.Duration(i)*time.Minute)
			sy.StartsAt = g.clock.now().Add(-time.Minute)
			g.alert.set(sy)
			g.once(t)
			inc := g.state(id)
			if inc.ID == "" {
				t.Fatalf("%s: no incident", id)
			}
			if inc.State == StatePROpen {
				inc.State = StateResolved
				g.put(t, inc)
			}
			last = inc
			g.alert.set()
			g.once(t)
			g.clock.add(time.Minute)
		}
		kinds = map[string]int{}
		attempts, _ := trace.Load(dir)
		for _, a := range attempts {
			for _, e := range a.Of(trace.KindEscalate) {
				kinds[e.Escalate.Kind+"/"+e.Escalate.To]++
			}
		}
		return prop.n, last, kinds
	}
	repeat := func() *decide.RepeatLimit { return &decide.RepeatLimit{Limit: 2, Window: 30 * time.Minute} }
	if prs, _, k := run(repeat()); prs != 6 || k[EscalateStorm+"/"+decide.RungHuman] != 0 || k[EscalateRepeat+"/"+decide.RungHuman] != 3 {
		t.Fatalf("repeat only: %d PRs (want 6), escalations %v", prs, k)
	}
	before := escalations[[2]string{EscalateStorm, decide.RungHuman}]
	r := repeat()
	r.Storm = decide.RepeatBound{Limit: 3, Window: 30 * time.Minute}
	prs, last, k := run(r)
	if prs != 3 || k[EscalateStorm+"/"+decide.RungHuman] != 6 {
		t.Fatalf("storm 3: %d PRs (want 3), escalations %v", prs, k)
	}
	if last.State != StateReportOnly || last.Outcome == nil || !strings.Contains(last.Outcome.Note, "3") || last.Diagnosis.Fix != nil {
		t.Fatalf("escalated: %s %+v", last.State, last.Outcome)
	}
	if escalations[[2]string{EscalateStorm, decide.RungHuman}]-before != 6 {
		t.Fatalf("metric: %d", escalations[[2]string{EscalateStorm, decide.RungHuman}]-before)
	}
	// the storm bound alone (no per-object limit) is a policy too
	if prs, _, _ := run(&decide.RepeatLimit{Storm: decide.RepeatBound{Limit: 3, Window: 30 * time.Minute}}); prs != 3 {
		t.Fatalf("storm alone: %d PRs", prs)
	}
	// the window: PRs older than it do not count (one fault every 20 minutes never reaches 3 within 30m)
	g := newCascadeRig(t, Options{Repeat: &decide.RepeatLimit{Storm: decide.RepeatBound{Limit: 3, Window: 30 * time.Minute}}})
	g.s.d.Diagnoser = ownRevertDiag{}
	prop := stampedProposer{g.prop, g.clock.now}
	g.s.d.Proposer = prop
	for i := range 6 {
		id := "slow-" + string(rune('a'+i))
		sy := sym(id, intake.KindRolloutStuck, "shop", "api", 0)
		sy.StartsAt = g.clock.now().Add(-time.Minute)
		g.alert.set(sy)
		g.once(t)
		if inc := g.state(id); inc.State == StatePROpen {
			inc.State = StateResolved
			g.put(t, inc)
		}
		g.alert.set()
		g.once(t)
		g.clock.add(20 * time.Minute)
	}
	if prop.n != 6 {
		t.Fatalf("spread over time: %d PRs (want 6)", prop.n)
	}
}

func TestRestartLimitStormAndLadderConfig(t *testing.T) {
	for _, body := range []string{
		"restart_limit: {storm: {limit: 0, window: 30m}}\n",
		"restart_limit: {storm: {limit: 3}}\n",
		"restart_limit: {repeat: {limit: 2, window: 30m, ladder: [human, mitigation]}}\n",
		"restart_limit: {repeat: {limit: 2, window: 30m, ladder: [rollback]}}\n",
	} {
		if _, err := loadYAML(t, "rules: ["+absRulesDir(t)+"]\n"+body); err == nil || !strings.Contains(err.Error(), "restart_limit") {
			t.Errorf("%q: %v", body, err)
		}
	}
	c, err := loadYAML(t, "rules: ["+absRulesDir(t)+"]\nrestart_limit: {storm: {limit: 3, window: 30m}}\n")
	if err != nil {
		t.Fatal(err)
	}
	if r := c.repeatLimit(); r == nil || r.Limit != 0 || r.Storm.Limit != 3 || r.Storm.Window != 30*time.Minute {
		t.Fatalf("storm alone: %+v", r)
	}
	c, err = loadYAML(t, "rules: ["+absRulesDir(t)+"]\nsafety_policy: {version: remedy.policy/v1, repeat: {limit: 2, window: 30m, ladder: [human]}, storm: {limit: 4, window: 1h}}\n")
	if err != nil {
		t.Fatal(err)
	}
	if r := c.repeatLimit(); r == nil || r.Limit != 2 || len(r.Ladder) != 1 || r.Storm.Limit != 4 {
		t.Fatalf("safety_policy: %+v", r)
	}
	if doc, _, err := c.EffectivePolicy(); err != nil || !strings.Contains(doc, "storm:") || !strings.Contains(doc, "ladder:") {
		t.Fatalf("policy show: %v\n%s", err, doc)
	}
	// off: neither appears (the effective policy and its digest are as before)
	c, _ = loadYAML(t, "rules: ["+absRulesDir(t)+"]\nrestart_limit: {repeat: {limit: 2, window: 30m}}\n")
	if doc, _, _ := c.EffectivePolicy(); strings.Contains(doc, "storm") || strings.Contains(doc, "ladder") {
		t.Fatalf("off shows storm / ladder:\n%s", doc)
	}
	if _, err := loadYAML(t, "rules: ["+absRulesDir(t)+"]\nrestart_limit: {storm: {limit: 3, window: 30m}}\nsafety_policy: {version: remedy.policy/v1, storm: {limit: 4, window: 1h}}\n"); err == nil || !strings.Contains(err.Error(), "storm") {
		t.Fatalf("both places: %v", err)
	}
}
