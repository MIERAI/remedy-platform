package knowledge

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// cpuRule: an active rule that concludes cpu_saturation on high cpu (it misses the leaks).
const cpuRule = `{"schema":"rule/v1","id":"cpu-high","category":"cpu_saturation","when":{"target_kind":["k8s-workload"]},
 "evidence":[{"name":"cpu","source":"bundle","query":"metric:cpu"}],
 "match":"cpu > 0.9","cause":"CPU 打满","layer":"L1",
 "fix":{"plugin":"issue","op":"open-issue","fields":{"title":"cpu"}},"priority":10}`

func dormantSet(t *testing.T, heapStatus string) *Set {
	t.Helper()
	var es []Entry
	for _, src := range []string{screenRule, cpuRule} {
		rs, err := rule.Parse([]byte(src), "t")
		if err != nil {
			t.Fatal(err)
		}
		es = append(es, FromRules(&rule.Set{Rules: rs})...)
	}
	es[0].Status = heapStatus // heap-leak
	set, err := NewSet(es)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// rcase: a case with heap and cpu evidence.
func rcase(id string, heap, cpu float64) *contract.Case {
	c := heapCase(id, "api", f(heap), contract.CaseExpect{})
	c.Recorded["cpu"] = contract.Recorded{Value: f(cpu)}
	return c
}

func TestRetestWakes(t *testing.T) {
	ctx := context.Background()
	set := dormantSet(t, StatusDemoted)
	sleeping, active, err := Dormant(set)
	if err != nil || len(sleeping) != 1 || sleeping[0].ID != "heap-leak" || len(active.Rules) != 1 {
		t.Fatalf("%v %+v %+v", err, sleeping, active)
	}
	at := func(m int) time.Time { return screenNow.Add(time.Duration(m) * time.Minute) }
	ai := func(inc, cat string, m int) contract.Outcome { o := verified(inc, cat); o.At = at(m); return o }
	cases := map[string]*contract.Case{
		"L1": rcase("L1", 900, 0.1), // a leak the model fixed: the active cpu rule missed it, the dormant rule is right
		"C1": rcase("C1", 10, 0.95), // cpu, the active rule was right
		"L0": rcase("L0", 900, 0.1), // an old leak beyond the recent window
	}
	outs := []contract.Outcome{ai("L1", "memory_leak", 3), ai("C1", "cpu_saturation", 2), ai("L0", "memory_leak", 1)}
	rc := RetestCases(ctx, outs, cases, active, DormantPolicy{Recent: 2, MinRight: 1})
	if len(rc) != 2 || rc[0].ID != "L1" || !rc[0].ActiveFailed || rc[1].ActiveFailed {
		t.Fatalf("%+v", rc)
	}
	r := Retest(ctx, sleeping[0], rc, DefaultPolicy, DormantPolicy{Recent: 2, MinRight: 1})
	if !r.Wake || len(r.Right) != 1 || r.Right[0] != "L1" || len(r.WrongFires) != 0 || r.Cases != 2 {
		t.Fatalf("%+v", r)
	}
	tr := WakeTransition(sleeping[0], r)
	if tr.From != StatusDemoted || tr.To != StatusShadow || !strings.Contains(tr.Why, "right on 1 [L1]") {
		t.Fatalf("%+v", tr)
	}
	// a wrong fire keeps it dormant: a cpu incident with a high heap
	cases["C2"] = rcase("C2", 900, 0.95)
	outs = append(outs, ai("C2", "cpu_saturation", 4))
	rc = RetestCases(ctx, outs, cases, active, DormantPolicy{Recent: 3, MinRight: 1})
	if r := Retest(ctx, sleeping[0], rc, DefaultPolicy, DormantPolicy{Recent: 3, MinRight: 1}); r.Wake || len(r.WrongFires) != 1 {
		t.Fatalf("%+v", r)
	}
	// min_right 2: one right is not enough
	rc = RetestCases(ctx, outs[:2], cases, active, DefaultDormant)
	if r := Retest(ctx, sleeping[0], rc, DefaultPolicy, DormantPolicy{Recent: 200, MinRight: 2}); r.Wake {
		t.Fatalf("%+v", r)
	}
	// a case a rule diagnosed correctly is not one where the active path failed, replay or not
	o := ai("L1", "memory_leak", 3)
	o.By = "rule"
	if rc := RetestCases(ctx, []contract.Outcome{o}, cases, active, DefaultDormant); rc[0].ActiveFailed {
		t.Fatalf("%+v", rc)
	}
}

func TestReplacement(t *testing.T) {
	set := dormantSet(t, StatusActive)
	// another memory_leak entry in shadow, and one active
	extra := func(id, status string) Entry {
		return Entry{ID: id, Kind: KindRule, Version: 1, Status: status, Family: "memory_leak"}
	}
	set2, _ := NewSet(append(append([]Entry(nil), set.Entries...), extra("leak-shadow", StatusShadow), extra("leak-active", StatusActive), extra("leak-gone", StatusDemoted)))
	rep := StatsReport{}
	if got := Replacement(set2, rep, nil, "heap-leak"); got != "leak-active" {
		t.Fatalf("active first: %s", got)
	}
	if got := Replacement(set2, rep, map[string]bool{"leak-active": true}, "heap-leak"); got != "leak-shadow" {
		t.Fatalf("not one being demoted: %s", got)
	}
	if got := Replacement(set, rep, nil, "heap-leak"); got != contract.ReplacementNone {
		t.Fatalf("none: %s", got)
	}
	ts := []Transition{{ID: "heap-leak", To: StatusDemoted, Why: "x"}, {ID: "cpu-high", To: StatusShadow, Why: "y"}}
	PlanReplacements(ts, set2, rep)
	if ts[0].Replacement != "leak-active" || !strings.HasSuffix(ts[0].Why, "replacement: leak-active") || ts[1].Replacement != "" {
		t.Fatalf("%+v", ts)
	}
	env := contract.KnowledgeEnvelope{ID: "heap-leak", Version: 1, Status: StatusActive}
	ts[0].From, ts[0].Version = StatusActive, "1"
	if err := ts[0].Apply(&env, "b", screenNow); err != nil || env.History[0].Replacement != "leak-active" {
		t.Fatalf("%v %+v", err, env)
	}
}

func TestCheckReplacements(t *testing.T) {
	set := dormantSet(t, StatusActive)
	extra, _ := NewSet(append(append([]Entry(nil), set.Entries...), Entry{ID: "leak-2", Kind: KindRule, Version: 1, Status: StatusShadow, Family: "memory_leak"}))
	for _, c := range []struct {
		ov   Override
		want string
	}{
		{Override{ID: "heap-leak", Status: StatusDemoted}, "names its replacement"},
		{Override{ID: "heap-leak", Status: StatusDemoted, Replacement: "none"}, ""},
		{Override{ID: "heap-leak", Status: StatusDemoted, Replacement: "leak-2"}, ""},
		{Override{ID: "heap-leak", Status: StatusDemoted, Replacement: "cpu-high"}, "family"},
		{Override{ID: "heap-leak", Status: StatusDemoted, Replacement: "nope"}, "no entry"},
		{Override{ID: "heap-leak", Status: StatusShadow, Replacement: "leak-2"}, "only goes with"},
	} {
		err := CheckReplacements([]Override{c.ov}, extra)
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%+v: %v", c.ov, err)
		}
	}
}
