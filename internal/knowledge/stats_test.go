package knowledge

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

var statsNow = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

func statsSet(t *testing.T) *Set {
	t.Helper()
	set, err := NewSet([]Entry{
		{ID: "r-cure", Kind: KindRule, Version: 1, Status: StatusActive, Family: "config_drift"},
		{ID: "r-fail", Kind: KindRule, Version: 1, Status: StatusActive, Family: "oom"},
		{ID: "r-demote", Kind: KindRule, Version: 1, Status: StatusActive, Family: "image"},
		{ID: "r-old", Kind: KindRule, Version: 2, Status: StatusActive, Family: "quota"},
		{ID: "r-idle", Kind: KindRule, Version: 1, Status: StatusActive, Family: "dns"},
		{ID: "diffdx:image", Kind: KindTree, Version: 1, Status: StatusActive, Family: "image"},
		{ID: "lookalike:image-pull", Kind: KindChecklist, Version: 1, Status: StatusActive, Family: "image-pull"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// out: an outcome of the given entry and state, minutes after a fixed time.
func out(inc, entry, state string, min int, verified []string, cure string) contract.Outcome {
	return contract.Outcome{Schema: contract.SchemaOutcome, Incident: inc, By: "rule", Entry: entry, State: state,
		Verified: verified, Cure: cure, At: time.Date(2026, 12, 1, 0, min, 0, 0, time.UTC)}
}

func entryOf(t *testing.T, r StatsReport, ref string) EntryStats {
	t.Helper()
	for _, e := range r.Entries {
		if e.Ref == ref {
			return e
		}
	}
	t.Fatalf("no %s in %+v", ref, r.Entries)
	return EntryStats{}
}

func TestStatsCountingRules(t *testing.T) {
	cause := []string{contract.VerifiedSymptom, contract.VerifiedCause}
	symptom := []string{contract.VerifiedSymptom}
	outs := []contract.Outcome{
		// r-cure: one real cure; a cure resting on the rollout (no cause check) and one whose cure says rollout even with
		// a cause listed do not count; symptom only is a verification, not a cure; report-only and no-fix are hits only.
		out("c1", "r-cure@1", contract.OutcomeResolved, 1, cause, contract.CureCauseRemoved),
		out("c2", "r-cure@1", contract.OutcomeResolved, 2, symptom, contract.CureRollout),
		out("c3", "r-cure@1", contract.OutcomeResolved, 3, cause, contract.CureRollout),
		out("c4", "r-cure@1", contract.OutcomeResolved, 4, symptom, ""),
		out("c5", "r-cure@1", contract.OutcomeReportOnly, 5, nil, ""),
		out("c6", "r-cure@1", contract.OutcomeNoFix, 6, nil, ""),
		out("c7", "r-cure@1", contract.OutcomeRejected, 7, nil, ""),
		// a cause check without a cure field (verify.cure off) still counts
		out("c8", "r-cure@1", contract.OutcomeResolved, 8, cause, ""),
		// r-fail: one failure → shadow
		out("f1", "r-fail@1", contract.OutcomeResolved, 1, cause, contract.CureCauseRemoved),
		out("f2", "r-fail@1", contract.OutcomeMitigated, 2, nil, ""),
		// r-demote: not-effective and regressed among the last 5 → demoted
		out("d1", "r-demote@1", contract.OutcomeNotEffective, 1, nil, ""),
		out("d2", "r-demote@1", contract.OutcomeResolved, 2, cause, contract.CureCauseRemoved),
		out("d3", "r-demote@1", contract.OutcomeRegressed, 3, nil, ""),
		// tree, via its candidate's entry
		out("t1", "diffdx:image@1", contract.OutcomeResolved, 1, cause, contract.CureCauseRemoved),
		// a version the set no longer has
		out("o1", "r-old@1", contract.OutcomeNotEffective, 1, nil, ""),
		// the mitigation track is not the diagnosis's outcome: counted nowhere
		func() contract.Outcome {
			o := out("c1", "r-cure@1", contract.OutcomeMitigated, 9, nil, "")
			o.Track = contract.TrackMitigation
			return o
		}(),
	}
	r := Stats(statsSet(t), outs, DefaultPolicy, statsNow)
	if r.Schema != StatsSchema || !r.At.Equal(statsNow) || r.Policy != DefaultPolicy {
		t.Fatalf("header %+v", r)
	}
	cases := []struct {
		ref                                       string
		hits, verif, cures, rollout, fails, lastF int
		lastN                                     int
		rule                                      string
		inSet                                     bool
	}{
		{"r-cure@1", 8, 5, 2, 2, 0, 0, 5, StatusActive, true},
		{"r-fail@1", 2, 2, 1, 0, 1, 1, 2, StatusShadow, true},
		{"r-demote@1", 3, 3, 1, 0, 2, 2, 3, StatusDemoted, true},
		{"diffdx:image@1", 1, 1, 1, 0, 0, 0, 1, StatusActive, true},
		{"r-idle@1", 0, 0, 0, 0, 0, 0, 0, StatusActive, true},
		{"lookalike:image-pull@1", 0, 0, 0, 0, 0, 0, 0, StatusActive, true},
		{"r-old@2", 0, 0, 0, 0, 0, 0, 0, StatusActive, true},
		{"r-old@1", 1, 1, 0, 0, 1, 1, 1, StatusShadow, false},
	}
	for _, c := range cases {
		e := entryOf(t, r, c.ref)
		got := []int{e.Hits, e.Verifications, e.VerifiedCures, e.RolloutOnly, e.Failures, e.Last.Failures, e.Last.Verifications}
		want := []int{c.hits, c.verif, c.cures, c.rollout, c.fails, c.lastF, c.lastN}
		if !reflect.DeepEqual(got, want) || e.RuleStatus != c.rule || e.InSet != c.inSet {
			t.Errorf("%s: counts %v rule %s in_set %v, want %v %s %v", c.ref, got, e.RuleStatus, e.InSet, want, c.rule, c.inSet)
		}
	}
	// every set entry first (set order), then the refs the set lacks
	if len(r.Entries) != 8 || r.Entries[7].Ref != "r-old@1" {
		t.Errorf("order %+v", r.Entries)
	}
	if r.Totals != (Totals{Outcomes: 16, Attributed: 15, Unattributed: 0, Mitigation: 1}) {
		t.Errorf("totals %+v", r.Totals)
	}
	if e := entryOf(t, r, "r-cure@1"); e.LastAt == nil || !e.LastAt.Equal(time.Date(2026, 12, 1, 0, 8, 0, 0, time.UTC)) {
		t.Errorf("last_at %v", e.LastAt)
	}
}

// Only failures among the last 5 verifications demote: two old ones followed by five passes only send it to shadow.
func TestStatsLastWindow(t *testing.T) {
	cause := []string{contract.VerifiedCause}
	outs := []contract.Outcome{
		out("a1", "r-demote@1", contract.OutcomeNotEffective, 1, nil, ""),
		out("a2", "r-demote@1", contract.OutcomeMitigated, 2, nil, ""),
		out("a3", "r-demote@1", contract.OutcomeReportOnly, 3, nil, ""), // not a verification: does not push the window
	}
	for i := 0; i < 5; i++ {
		outs = append(outs, out(fmt.Sprintf("b%d", i), "r-demote@1", contract.OutcomeResolved, 10+i, cause, contract.CureCauseRemoved))
	}
	e := entryOf(t, Stats(statsSet(t), outs, DefaultPolicy, statsNow), "r-demote@1")
	if e.Failures != 2 || e.Last != (Window{Verifications: 5, Failures: 0}) || e.RuleStatus != StatusShadow || e.VerifiedCures != 5 {
		t.Errorf("%+v", e)
	}
	// one more failure now: 1 of the last 5 → still shadow; a second → demoted
	outs = append(outs, out("c1", "r-demote@1", contract.OutcomeRegressed, 20, nil, ""))
	if e := entryOf(t, Stats(statsSet(t), outs, DefaultPolicy, statsNow), "r-demote@1"); e.Last.Failures != 1 || e.RuleStatus != StatusShadow {
		t.Errorf("%+v", e)
	}
	outs = append(outs, out("c2", "r-demote@1", contract.OutcomeNotEffective, 21, nil, ""))
	if e := entryOf(t, Stats(statsSet(t), outs, DefaultPolicy, statsNow), "r-demote@1"); e.Last != (Window{5, 2}) || e.RuleStatus != StatusDemoted {
		t.Errorf("%+v", e)
	}
}

func TestStatsUnattributed(t *testing.T) {
	cause := []string{contract.VerifiedCause}
	ai := out("u3", "", contract.OutcomeResolved, 3, cause, contract.CureCauseRemoved)
	ai.By, ai.Category = "ai", "oom"
	outs := []contract.Outcome{
		func() contract.Outcome {
			o := out("u1", "", contract.OutcomeResolved, 1, cause, contract.CureCauseRemoved)
			o.Category = "image"
			return o
		}(),
		func() contract.Outcome {
			o := out("u2", "", contract.OutcomeResolved, 2, nil, contract.CureRollout)
			o.Category = "image"
			return o
		}(),
		ai,
	}
	r := Stats(statsSet(t), outs, DefaultPolicy, statsNow)
	want := []Unattributed{
		{By: "ai", Category: "oom", Outcomes: 1, Verifications: 1, VerifiedCures: 1},
		{By: "rule", Category: "image", Candidates: []string{"r-demote@1"}, Outcomes: 2, Verifications: 2, VerifiedCures: 1, RolloutOnly: 1},
	}
	if !reflect.DeepEqual(r.Unattributed, want) {
		t.Errorf("unattributed %+v", r.Unattributed)
	}
	if r.Totals != (Totals{Outcomes: 3, Unattributed: 3}) {
		t.Errorf("totals %+v", r.Totals)
	}
	for _, e := range r.Entries {
		if e.Hits != 0 || e.RuleStatus != StatusActive {
			t.Errorf("%+v", e)
		}
	}
}

func TestPolicyRuleStatus(t *testing.T) {
	p := DefaultPolicy
	for _, c := range []struct {
		status         string
		fails, windowF int
		want           string
	}{
		{StatusActive, 0, 0, StatusActive},
		{StatusActive, 1, 0, StatusShadow},
		{StatusActive, 1, 1, StatusShadow},
		{StatusActive, 2, 2, StatusDemoted},
		{StatusShadow, 0, 0, StatusShadow},
		{StatusDemoted, 0, 0, StatusDemoted},
	} {
		if got := p.RuleStatus(c.status, c.fails, c.windowF); got != c.want {
			t.Errorf("%+v: %s", c, got)
		}
	}
}

// shadowOut: an outcome concluded by another stage (the model) on which entry would have concluded category.
func shadowOut(inc string, min int, entry, shadowCat, cat string, verified bool) contract.Outcome {
	o := contract.Outcome{Schema: contract.SchemaOutcome, Incident: inc, By: "ai", Category: cat, State: "report-only",
		Shadow: []contract.Shadow{{Entry: entry, Category: shadowCat}}, At: time.Date(2026, 12, 1, 0, min, 0, 0, time.UTC)}
	if verified {
		o.State, o.Verified = contract.OutcomeResolved, []string{contract.VerifiedSymptom, contract.VerifiedCause}
	}
	return o
}

func shadowSet(t *testing.T, since time.Time) *Set {
	t.Helper()
	set, err := NewSet([]Entry{{ID: "r-new", Kind: KindRule, Version: 1, Status: StatusShadow, Family: "oom", Since: since}})
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func TestStatsShadowPromotion(t *testing.T) {
	// newest first: 3 consecutive right, then a wrong one, older
	outs := []contract.Outcome{
		shadowOut("i5", 5, "r-new@1", "oom", "oom", true),
		shadowOut("i4", 4, "r-new@1", "oom", "oom", true),
		shadowOut("i3", 3, "r-new@1", "oom", "oom", true),
		shadowOut("i2", 2, "r-new@1", "oom", "cpu", true),
	}
	e := entryOf(t, Stats(shadowSet(t, time.Time{}), outs, DefaultPolicy, statsNow), "r-new@1")
	if e.ShadowCorrect != 3 || e.ShadowWrong != 1 || e.ShadowStreak != 3 || e.ShadowLast != (Window{4, 1}) || e.RuleStatus != StatusActive {
		t.Fatalf("%+v", e)
	}
	// two right: stays shadow
	e = entryOf(t, Stats(shadowSet(t, time.Time{}), outs[1:], DefaultPolicy, statsNow), "r-new@1")
	if e.ShadowStreak != 2 || e.RuleStatus != StatusShadow {
		t.Fatalf("%+v", e)
	}
	// the reference is the verified cause, not the model: the model said oom but nothing verified it → undecided
	unverified := []contract.Outcome{shadowOut("i9", 9, "r-new@1", "oom", "oom", false), outs[1], outs[2]}
	e = entryOf(t, Stats(shadowSet(t, time.Time{}), unverified, DefaultPolicy, statsNow), "r-new@1")
	if e.ShadowUndecided != 1 || e.ShadowCorrect != 2 || e.RuleStatus != StatusShadow {
		t.Fatalf("%+v", e)
	}
	// a human's correction is the truth: the model was wrong (cpu), verified, the human says oom → the shadow was right
	h := shadowOut("i8", 8, "r-new@1", "oom", "cpu", true)
	h.Human, h.Actual = "incorrect", "oom"
	if d, c := ShadowVerdict(h.Shadow[0], h); d { // incorrect: the verification judged the wrong cause
		t.Errorf("incorrect counted: %v %v", d, c)
	}
	h.Human = ""
	if d, c := ShadowVerdict(h.Shadow[0], h); !d || !c {
		t.Errorf("actual: %v %v", d, c)
	}
	// verdicts before the entry entered shadow do not count toward the streak
	e = entryOf(t, Stats(shadowSet(t, outs[0].At), outs, DefaultPolicy, statsNow), "r-new@1")
	if e.ShadowStreak != 1 || e.ShadowCorrect != 3 || e.RuleStatus != StatusShadow || e.Since == nil {
		t.Fatalf("since: %+v", e)
	}
}

func TestStatsShadowDemotion(t *testing.T) {
	outs := []contract.Outcome{
		shadowOut("i5", 5, "r-new@1", "oom", "cpu", true),
		shadowOut("i4", 4, "r-new@1", "oom", "oom", true),
		shadowOut("i3", 3, "r-new@1", "oom", "oom", true),
		shadowOut("i2", 2, "r-new@1", "oom", "cpu", true),
	}
	e := entryOf(t, Stats(shadowSet(t, time.Time{}), outs, DefaultPolicy, statsNow), "r-new@1")
	if e.ShadowLast != (Window{4, 2}) || e.ShadowStreak != 0 || e.RuleStatus != StatusDemoted {
		t.Fatalf("%+v", e)
	}
	// one wrong in the window: still shadow
	e = entryOf(t, Stats(shadowSet(t, time.Time{}), outs[:3], DefaultPolicy, statsNow), "r-new@1")
	if e.RuleStatus != StatusShadow {
		t.Fatalf("%+v", e)
	}
	// a different fix op on the same category is wrong
	o := shadowOut("i1", 1, "r-new@1", "oom", "oom", true)
	o.Op, o.Shadow[0].Fix = "bump-memory", "rollback"
	if d, c := ShadowVerdict(o.Shadow[0], o); !d || c {
		t.Errorf("fix: %v %v", d, c)
	}
}

func TestStatsSkipsSharedDiagnoses(t *testing.T) {
	lead := out("i1", "r-cure@1", contract.OutcomeResolved, 1, []string{contract.VerifiedCause}, "")
	shared := out("i2", "r-cure@1", "report-only", 2, nil, "")
	shared.SharedFrom = "i1"
	sh := shadowOut("i3", 3, "r-new@1", "oom", "oom", true)
	sh.SharedFrom = "i1"
	set, _ := NewSet(append(statsSet(t).Entries, Entry{ID: "r-new", Kind: KindRule, Version: 1, Status: StatusShadow, Family: "oom"}))
	r := Stats(set, []contract.Outcome{lead, shared, sh}, DefaultPolicy, statsNow)
	if e := entryOf(t, r, "r-cure@1"); e.Hits != 1 {
		t.Errorf("shared hit counted: %+v", e)
	}
	if e := entryOf(t, r, "r-new@1"); e.ShadowCorrect+e.ShadowWrong+e.ShadowUndecided != 0 {
		t.Errorf("shared shadow counted: %+v", e)
	}
	if r.Totals.Shared != 2 || r.Totals.Outcomes != 3 {
		t.Errorf("totals %+v", r.Totals)
	}
}

// A wrong revert review turns its regressed outcome into a hit without a verification; reviews are not hits.
func TestStatsWrongRevert(t *testing.T) {
	reg := out("w1", "r-fail@1", contract.OutcomeRegressed, 1, nil, "")
	reg.Proposal = "p1"
	r := Stats(statsSet(t), []contract.Outcome{reg}, DefaultPolicy, statsNow)
	if e := entryOf(t, r, "r-fail@1"); e.Hits != 1 || e.Failures != 1 {
		t.Fatalf("%+v", e)
	}
	rev := reg
	rev.State, rev.At = contract.OutcomeRevertWrong, reg.At.Add(time.Hour)
	r = Stats(statsSet(t), []contract.Outcome{reg, rev}, DefaultPolicy, statsNow)
	if e := entryOf(t, r, "r-fail@1"); e.Hits != 1 || e.Verifications != 0 || e.Failures != 0 || r.Totals.Reviews != 1 || r.Totals.WrongReverts != 1 {
		t.Fatalf("%+v %+v", e, r.Totals)
	}
}
