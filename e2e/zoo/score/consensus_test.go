package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Fixtures for the consensus rule (yardstick-v1), the completeness check and the mechanism markers. As in
// score_test.go: synthetic result directories built from maps.

// withID: a diagnosis map with a diagnosis id.
func withID(id string, d m) m {
	o := m{"id": id}
	for k, v := range d {
		o[k] = v
	}
	return o
}

// at: an incident with a creation time (RFC 3339 seconds) and a diagnosis.
func at(id, target, created string, d m) m {
	return inc(id, target, "pod-not-ready", m{"CreatedAt": created, "Diagnosis": d})
}

func consOf(t *testing.T, incs []m, k keyRow) scenarioScore {
	t.Helper()
	k.ID = "s"
	return scoreOne(t, []m{res("s", nil)}, map[string][]m{"s": incs}, k)["s"]
}

var kImage = keyRow{W: "image", O: "gitops_change", Action: "report-only"}

// Rule 5: the most voted W wins, even against the earliest incident.
func TestConsensusMajorityBeatsEarliest(t *testing.T) {
	got := consOf(t, []m{
		at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("ai", "x", "probe", "gitops_change")),
		at("inc-000002", "web", "2026-01-01T00:00:02Z", concl("ai", "x", "image", "gitops_change")),
		at("inc-000003", "db", "2026-01-01T00:00:03Z", concl("ai", "x", "image", "gitops_change")),
	}, kImage)
	if got.WConsensus != "image" || !got.WConsensusOk || got.ConsensusVotes != 2 || got.ConsensusVoter != 3 || got.NoDiag {
		t.Fatalf("%+v", got)
	}
	// The root-incident reading (the first incident here) stays what it was: wrong.
	if got.WOk || !got.WAny {
		t.Fatalf("existing readings changed: %+v", got)
	}
}

// Rule 5: a tie goes to the W of the earliest created incident (CreatedAt, then id), whatever the file order.
func TestConsensusTieTakesEarliest(t *testing.T) {
	// File order is the reverse of creation order.
	got := consOf(t, []m{
		at("inc-000009", "db", "2026-01-01T00:00:09Z", concl("ai", "x", "probe", "gitops_change")),
		at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("ai", "x", "image", "gitops_change")),
	}, kImage)
	if got.WConsensus != "image" || !got.WConsensusOk || got.ConsensusVotes != 1 {
		t.Fatalf("earliest by CreatedAt: %+v", got)
	}
	// Same CreatedAt: the smaller incident id.
	got = consOf(t, []m{
		at("inc-000002", "db", "2026-01-01T00:00:01Z", concl("ai", "x", "probe", "gitops_change")),
		at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("ai", "x", "image", "gitops_change")),
	}, kImage)
	if got.WConsensus != "image" {
		t.Fatalf("tie on time goes to the smaller id: %+v", got)
	}
	// Times are compared as times, not as text: 02:00 +01:00 is earlier than 02:00:00Z.
	got = consOf(t, []m{
		at("inc-000001", "web", "2026-01-01T02:00:00Z", concl("ai", "x", "probe", "gitops_change")),
		at("inc-000002", "db", "2026-01-01T02:00:00+01:00", concl("ai", "x", "image", "gitops_change")),
	}, kImage)
	if got.WConsensus != "image" {
		t.Fatalf("instants compared: %+v", got)
	}
}

// Rule 2: an incident whose diagnosis id contains /correlated/ shares another incident's diagnosis and casts no vote.
func TestConsensusSharedDiagnosisDeduplicated(t *testing.T) {
	got := consOf(t, []m{
		at("inc-000001", "web", "2026-01-01T00:00:01Z", withID("sym-1/diag", concl("ai", "x", "probe", "gitops_change"))),
		at("inc-000002", "web", "2026-01-01T00:00:02Z", withID("sym-2/correlated/inc-000001", concl("ai", "x", "probe", "gitops_change"))),
		at("inc-000003", "web", "2026-01-01T00:00:03Z", withID("sym-3/correlated/inc-000001", concl("ai", "x", "probe", "gitops_change"))),
		at("inc-000004", "db", "2026-01-01T00:00:04Z", withID("sym-4/diag", concl("ai", "x", "image", "gitops_change"))),
	}, kImage)
	// Without the de-duplication probe would have 3 votes against 1; with it 1 against 1 and the earlier probe wins the
	// tie, so check the counts, then a variant where the copies would flip the result.
	if got.ConsensusVoter != 2 || got.ConsensusVotes != 1 {
		t.Fatalf("copies must not vote: %+v", got)
	}
	got = consOf(t, []m{
		at("inc-000001", "db", "2026-01-01T00:00:01Z", withID("sym-1/diag", concl("ai", "x", "image", "gitops_change"))),
		at("inc-000002", "web", "2026-01-01T00:00:02Z", withID("sym-2/diag", concl("ai", "x", "probe", "gitops_change"))),
		at("inc-000003", "web", "2026-01-01T00:00:03Z", withID("sym-3/correlated/inc-000002", concl("ai", "x", "probe", "gitops_change"))),
	}, kImage)
	if got.WConsensus != "image" || !got.WConsensusOk {
		t.Fatalf("a shared copy outvoted the original: %+v", got)
	}
	// A diagnosis id without the marker is not a copy.
	got = consOf(t, []m{
		at("inc-000001", "db", "2026-01-01T00:00:01Z", withID("sym-1/diag", concl("ai", "x", "image", "gitops_change"))),
		at("inc-000002", "web", "2026-01-01T00:00:02Z", withID("sym-2/diag", concl("ai", "x", "probe", "gitops_change"))),
		at("inc-000003", "web", "2026-01-01T00:00:03Z", withID("sym-3/diag", concl("ai", "x", "probe", "gitops_change"))),
	}, kImage)
	if got.WConsensus != "probe" || got.WConsensusOk {
		t.Fatalf("%+v", got)
	}
}

// Rule 3 and 6: no conclusion, no vote; when nothing votes the run is wrong and counted apart (not as a wrong W).
func TestConsensusNoConclusionIsNoDiagnosis(t *testing.T) {
	noConcl := m{"by": "ai"}                                                     // diagnosis without a conclusion
	emptyCat := m{"by": "ai", "conclusion": m{"category": "", "where": "image"}} // a where without a category is no conclusion
	got := consOf(t, []m{
		at("inc-000001", "web", "2026-01-01T00:00:01Z", noConcl),
		at("inc-000002", "web", "2026-01-01T00:00:02Z", emptyCat),
		inc("inc-000003", "web", "x", m{}), // no diagnosis at all
	}, kImage)
	if !got.NoDiag || got.WConsensusOk || got.WConsensus != "" || got.ConsensusVoter != 0 {
		t.Fatalf("%+v", got)
	}
	if got.Status != stNoConclusion {
		t.Fatalf("the chain status stays what it was: %+v", got)
	}
	// An unconcluded incident beside a concluded one does not vote and does not make it "no diagnosis".
	got = consOf(t, []m{
		at("inc-000001", "web", "2026-01-01T00:00:01Z", noConcl),
		at("inc-000002", "web", "2026-01-01T00:00:02Z", concl("ai", "x", "image", "gitops_change")),
	}, kImage)
	if got.NoDiag || !got.WConsensusOk || got.ConsensusVoter != 1 {
		t.Fatalf("%+v", got)
	}
	// Concluded, but no W can be derived (unknown category, no where): no vote.
	got = consOf(t, []m{at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("ai", "no_such_category", "", ""))}, kImage)
	if !got.NoDiag || got.WConsensusOk {
		t.Fatalf("%+v", got)
	}
	// No incident at all: also no diagnosis (a wrong run, apart from a wrong W), and the summary counts it.
	got = consOf(t, nil, kImage)
	sm := summarize([]scenarioScore{got})
	if !got.NoDiag || sm.NoDiag != 1 || sm.ConsOk != 0 || sm.Faults != 1 {
		t.Fatalf("%+v %+v", got, sm)
	}
}

// Rule 7: the KEY's W_alt is accepted.
func TestConsensusAcceptsWAlt(t *testing.T) {
	k := keyRow{W: "image", WAlt: "startup_config", O: "gitops_change", Action: "report-only"}
	got := consOf(t, []m{at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("ai", "x", "startup_config", "gitops_change"))}, k)
	if !got.WConsensusOk || got.WConsensus != "startup_config" {
		t.Fatalf("%+v", got)
	}
	got = consOf(t, []m{at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("ai", "x", "probe", "gitops_change"))}, k)
	if got.WConsensusOk || got.NoDiag {
		t.Fatalf("a wrong W is wrong, not undiagnosed: %+v", got)
	}
}

// Rule 4: the W of an incident is the conclusion's where; else the category's (axisrules.AxesOf); config_drift else the diff.
func TestConsensusWhereSources(t *testing.T) {
	// where wins over the category's own where.
	got := consOf(t, []m{at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("ai", "scheduling_failure", "image", "gitops_change"))}, kImage)
	if got.WConsensus != "image" || !got.WConsensusOk {
		t.Fatalf("conclusion where first: %+v", got)
	}
	// No where: the category's W.
	got = consOf(t, []m{at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("rule", "scheduling_failure", "", ""))},
		keyRow{W: "scheduling", O: "gitops_change", Action: "report-only"})
	if got.WConsensus != "scheduling" || !got.WConsensusOk {
		t.Fatalf("category W: %+v", got)
	}
	// config_drift, no where: from the drift diffs.
	drift := at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("rule", "config_drift", "", ""))
	drift["Symptom"].(m)["target"].(m)["labels"] = m{"remedy_k8s_drift_diffs": "container web image x:1 (desired y:1)"}
	got = consOf(t, []m{drift}, kImage)
	if got.WConsensus != "image" || !got.WConsensusOk {
		t.Fatalf("drift W: %+v", got)
	}
	// config_drift whose diffs name nothing known: no vote.
	drift2 := at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("rule", "config_drift", "", ""))
	drift2["Symptom"].(m)["target"].(m)["labels"] = m{"remedy_k8s_drift_diffs": "annotation changed"}
	if got = consOf(t, []m{drift2}, kImage); !got.NoDiag {
		t.Fatalf("%+v", got)
	}
}

// Rule 1: baseline-undo / regression-watch incidents are not subjects.
func TestConsensusExcludesAuxiliaryIncidents(t *testing.T) {
	aux := func(id, src, created, w string) m {
		i := at(id, "web", created, concl("rule", "x", w, ""))
		i["Symptom"].(m)["source"] = src
		return i
	}
	got := consOf(t, []m{
		aux("inc-000001", "baseline-undo", "2026-01-01T00:00:01Z", "probe"),
		aux("inc-000002", "regression-watch", "2026-01-01T00:00:02Z", "probe"),
		at("inc-000003", "web", "2026-01-01T00:00:03Z", concl("ai", "x", "image", "gitops_change")),
	}, kImage)
	if got.WConsensus != "image" || got.ConsensusVoter != 1 || !got.WConsensusOk {
		t.Fatalf("%+v", got)
	}
	got = consOf(t, []m{aux("inc-000001", "baseline-undo", "2026-01-01T00:00:01Z", "image")}, kImage)
	if !got.NoDiag {
		t.Fatalf("only auxiliary incidents: nothing votes: %+v", got)
	}
}

// Controls (the KEY says no fault) take no part; a scenario outside the KEY gets the value and no verdict.
func TestConsensusControlsAndUnkeyed(t *testing.T) {
	incs := map[string][]m{
		"ctl": {at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("ai", "x", "image", "gitops_change"))},
		"ext": {at("inc-000002", "web", "2026-01-01T00:00:01Z", concl("ai", "x", "image", "gitops_change"))},
		"nof": nil,
	}
	got := scoreOne(t, []m{res("ctl", nil), res("ext", nil), res("nof", nil)}, incs,
		keyRow{ID: "ctl", W: "not_a_fault", O: "none", Action: "no-fix"},
		keyRow{ID: "nof", W: "not_a_fault", O: "none", Action: "no-fix"})
	for _, id := range []string{"ctl", "nof"} {
		if s := got[id]; s.WConsensus != "" || s.WConsensusOk || s.NoDiag || s.AITotal != 0 {
			t.Errorf("control %s takes no part: %+v", id, s)
		}
	}
	if s := got["ctl"]; s.ControlOk {
		t.Errorf("the existing control verdict still applies (a conclusion on a control is a false alarm): %+v", s)
	}
	if s := got["ext"]; s.Kind != "unkeyed" || s.WConsensus != "image" || s.WConsensusOk || s.NoDiag {
		t.Errorf("unkeyed: value, no verdict: %+v", s)
	}
	sm := summarize([]scenarioScore{got["ctl"], got["ext"], got["nof"]})
	if sm.Faults != 0 || sm.ConsOk != 0 || sm.NoDiag != 0 {
		t.Errorf("%+v", sm)
	}
}

// The model's own diagnoses at incident level: model-made, not auxiliary, not shared, with a W; right = in {W, W_alt}.
func TestAIStatsAndTokensPerConsensus(t *testing.T) {
	a := at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("ai", "x", "image", "gitops_change"))
	a["Cost"] = costOf(300, 100, 1)
	b := at("inc-000002", "web", "2026-01-01T00:00:02Z", concl("ai", "x", "probe", "gitops_change"))
	b["Cost"] = costOf(500, 100, 1)
	rule := at("inc-000003", "web", "2026-01-01T00:00:03Z", concl("rule", "scheduling_failure", "", "")) // not the model
	shared := at("inc-000004", "web", "2026-01-01T00:00:04Z", withID("s/correlated/inc-000001", concl("ai", "x", "probe", "")))
	noW := at("inc-000005", "web", "2026-01-01T00:00:05Z", concl("ai", "no_such_category", "", ""))
	got := consOf(t, []m{a, b, rule, shared, noW}, kImage)
	if got.AITotal != 2 || got.AIOk != 1 {
		t.Fatalf("%+v", got)
	}
	// Tokens per consensus-right diagnosis: all fault tokens / consensus-right faults.
	ok := scenarioScore{Kind: "fault", InKey: true, WConsensusOk: true, TokensIn: 600, TokensOut: 200, TokensKnown: true}
	bad := scenarioScore{Kind: "fault", InKey: true, TokensIn: 300, TokensOut: 100, TokensKnown: true}
	sm := summarize([]scenarioScore{ok, bad})
	if sm.ConsOk != 1 || sm.FaultTokens != 1200 || sm.TokensPerConsOk() != 1200 {
		t.Fatalf("%+v", sm)
	}
	if (summary{}).TokensPerConsOk() != 0 {
		t.Fatal("no consensus-right diagnosis: no cost per diagnosis")
	}
}

// Completeness: a scenario the KEY expects but the run has no result for is NO RESULT: not a miss, in no denominator,
// and shown apart; "results / expected" says how complete the run is.
func TestCompletenessNoResultIsNotAMiss(t *testing.T) {
	good := map[string][]m{"a": {at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("ai", "x", "image", "gitops_change"))}}
	dir := mkRun(t, []m{res("a", nil)}, good)
	key, order := keyOf(
		keyRow{ID: "a", W: "image", O: "gitops_change", Action: "report-only"},
		keyRow{ID: "b", W: "image", O: "gitops_change", Action: "report-only"},
		keyRow{ID: "c", W: "not_a_fault", O: "none", Action: "no-fix"},
		keyRow{ID: "d", W: "image", O: "gitops_change", Action: "report-only"})
	lr, _ := loadRun(dir)
	rows := scoreRun(lr, key, order, defaultPolicy)
	sm := summarize(rows)
	if sm.Expected != 4 || sm.WithResult != 1 || sm.Missing != 3 {
		t.Fatalf("%+v", sm)
	}
	if sm.Faults != 1 || sm.Controls != 0 || sm.ConsOk != 1 || sm.NoDiag != 0 || sm.Undetected != 0 || sm.NoConclusion != 0 {
		t.Fatalf("a missing scenario leaked into a denominator or a miss count: %+v", sm)
	}
	for _, r := range rows[1:] {
		if !r.Missing || r.WConsensusOk || r.NoDiag || r.Status != "" {
			t.Fatalf("no result is not a verdict: %+v", r)
		}
	}
	// Across the runs of an arm: counted as no_result, never in N.
	dir2 := mkRun(t, []m{res("a", nil), res("b", nil)}, map[string][]m{
		"a": good["a"], "b": {at("inc-000002", "web", "2026-01-01T00:00:01Z", concl("ai", "x", "probe", "gitops_change"))}})
	lr2, _ := loadRun(dir2)
	rows2 := scoreRun(lr2, key, order, defaultPolicy)
	a := &arm{Label: "x", Runs: []*runReport{{Scenarios: rows, Summary: sm}, {Scenarios: rows2, Summary: summarize(rows2)}}}
	armRates(a)
	armCard(a)
	for _, x := range a.Rates {
		switch x.ID {
		case "b":
			if x.N != 1 || x.NoRes != 1 || x.Cons != 0 || x.NoDiag != 0 {
				t.Errorf("b: %+v", x)
			}
		case "d":
			if x.N != 0 || x.NoRes != 2 {
				t.Errorf("d: %+v", x)
			}
		}
	}
	if a.Card.Expected != 8 || a.Card.WithResult != 3 || a.Card.Faults != 3 || a.Card.ConsOk != 2 {
		t.Errorf("%+v", a.Card)
	}
	// The report says so in words and in the counts.
	var b strings.Builder
	(&runReport{Dir: "d", Scenarios: rows, Summary: sm}).markdown(&b, "run")
	out := b.String()
	for _, want := range []string{"NO RESULT (not run or not finished): not scored, not a miss", "results for 1 of 4 expected scenarios", "INCOMPLETE: 3 scenarios have no result"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "not run |") {
		t.Errorf("the old wording says nothing about finished or not:\n%s", out)
	}
	// A complete run carries no INCOMPLETE banner.
	var c strings.Builder
	(&runReport{Dir: "d", Scenarios: rows2[:2], Summary: summarize(rows2[:2])}).markdown(&c, "run")
	if strings.Contains(c.String(), "INCOMPLETE") {
		t.Errorf("complete run flagged:\n%s", c.String())
	}
}

// Every row of the per-scenario table has as many cells as the header (a new column must not shift the others).
func TestRunTableCellsAlign(t *testing.T) {
	incs := map[string][]m{
		"a": {at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("ai", "x", "image", "gitops_change"))},
		"n": nil,
	}
	dir := mkRun(t, []m{res("a", nil), res("n", nil), res("bad", m{"invalid": "unclean"}), res("ext", nil)}, incs)
	lr, _ := loadRun(dir)
	key, order := keyOf(keyRow{ID: "a", W: "image", O: "gitops_change", Action: "report-only"}, keyRow{ID: "n", W: "image", O: "gitops_change", Action: "report-only"},
		keyRow{ID: "bad", W: "image", O: "gitops_change", Action: "report-only"}, keyRow{ID: "gone", W: "image", O: "gitops_change", Action: "report-only"})
	rows := scoreRun(lr, key, order, defaultPolicy)
	var b strings.Builder
	(&runReport{Dir: "d", Scenarios: rows, Summary: summarize(rows)}).markdown(&b, "run")
	cols := -1
	n := 0
	for _, l := range strings.Split(b.String(), "\n") {
		if !strings.HasPrefix(l, "| ") && !strings.HasPrefix(l, "|---") {
			continue
		}
		if strings.HasPrefix(l, "|---") || strings.HasPrefix(l, "| scenario ") || strings.HasPrefix(l, "| a ") || strings.HasPrefix(l, "| n ") ||
			strings.HasPrefix(l, "| bad ") || strings.HasPrefix(l, "| gone ") || strings.HasPrefix(l, "| ext ") {
			c := strings.Count(l, "|") - 1
			if cols < 0 {
				cols = c
			}
			if c != cols {
				t.Errorf("%d cells, header has %d: %s", c, cols, l)
			}
			n++
		}
	}
	if n != 7 {
		t.Errorf("checked %d lines", n)
	}
	if !strings.Contains(b.String(), "no diagnosis x") {
		t.Errorf("a run where no incident voted must say so:\n%s", b.String())
	}
}

// Arm comparison on the consensus metric, paired by scenario like the others.
func TestConsensusComparison(t *testing.T) {
	mk := func(w string) map[string][]m {
		return map[string][]m{"a": {at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("ai", "x", w, "gitops_change"))}}
	}
	key, order := keyOf(keyRow{ID: "a", W: "image", O: "gitops_change", Action: "report-only"}, keyRow{ID: "ctl", W: "not_a_fault", O: "none", Action: "no-fix"})
	dirs := map[string]string{"A1": mkRun(t, []m{res("a", nil)}, mk("probe")), "B1": mkRun(t, []m{res("a", nil)}, mk("image"))}
	arms, err := scoreArms(multi{{"A", dirs["A1"]}, {"B", dirs["B1"]}}, key, order, defaultPolicy, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := compareAll(arms, "")
	if err != nil {
		t.Fatal(err)
	}
	var cons *comparison
	for i := range cs {
		if cs[i].Metric == "consensus" {
			cons = &cs[i]
		}
	}
	if cons == nil || cons.Improved != 1 || len(cons.Rows) != 1 || cons.Rows[0].ID != "a" {
		t.Fatalf("%+v", cs)
	}
	var b strings.Builder
	cons.markdown(&b)
	if !strings.Contains(b.String(), "diagnosis W by consensus (yardstick-v1)") {
		t.Errorf("%s", b.String())
	}
	md := render(arms, cs, "KEY.tsv")
	for _, want := range []string{"yardstick-v1", "not a confidence of the model", "## Scorecard", "consensus W right"} {
		if !strings.Contains(md, want) {
			t.Errorf("report lacks %q", want)
		}
	}
}

func TestMarkerFlag(t *testing.T) {
	var f markerFlag
	if err := f.Set("hint=check the probe=path"); err != nil {
		t.Fatal(err)
	}
	if len(f) != 1 || f[0].Name != "hint" || f[0].Text != "check the probe=path" {
		t.Fatalf("%+v", f)
	}
	for _, bad := range []string{"noequals", "=text", "name=", " =x"} {
		if err := f.Set(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := f.Set("hint=again"); err == nil {
		t.Error("duplicate name accepted")
	}
}

// -marker: per scenario, the valid runs with a result whose incidents.json holds the string (as written or as a JSON
// string would carry it), and the ai-runs context_docs when those files exist.
func TestMechanismMarkers(t *testing.T) {
	withText := func(txt string) map[string][]m {
		return map[string][]m{"a": {at("inc-000001", "web", "2026-01-01T00:00:01Z", m{"by": "ai", "reason": txt, "conclusion": m{"category": "x", "where": "image"}})}}
	}
	d1 := mkRun(t, []m{res("a", nil), res("b", nil)}, withText("see NEWHINT-77 here"))
	d2 := mkRun(t, []m{res("a", nil)}, withText("nothing"))
	d3 := mkRun(t, []m{res("a", m{"invalid": "unclean"})}, withText("NEWHINT-77")) // invalid: in no denominator
	d4 := mkRun(t, []m{res("a", nil)}, withText("say \"quoted\" hint\nnext line")) // JSON-escaped in the file
	// ai-runs of run 1, scenario a: one file has the text in context_docs, one has it only in the transcript.
	writeJSON(t, filepath.Join(d1, "a", "state", "ai-runs", "1.json"), m{"context_docs": []string{"doc with NEWHINT-77"}, "transcript": "x"})
	writeJSON(t, filepath.Join(d1, "a", "state", "ai-runs", "2.json"), m{"context_docs": []string{"other"}, "transcript": "NEWHINT-77"})
	writeJSON(t, filepath.Join(d2, "a", "state", "ai-runs", "1.json"), m{"context_docs": []string{"other"}})
	key, order := keyOf(keyRow{ID: "a", W: "image", O: "gitops_change", Action: "report-only"}, keyRow{ID: "b", W: "image", O: "gitops_change", Action: "report-only"},
		keyRow{ID: "z", W: "image", O: "gitops_change", Action: "report-only"})
	ms := []marker{{"hint", "NEWHINT-77"}, {"quote", "say \"quoted\" hint\nnext"}}
	arms, err := scoreArms(multi{{"A", d1}, {"A", d2}, {"A", d3}, {"A", d4}}, key, order, defaultPolicy, ms)
	if err != nil {
		t.Fatal(err)
	}
	st := map[string]markerStat{}
	for _, x := range arms[0].Markers {
		st[x.Scenario+"/"+x.Name] = x
	}
	if x := st["a/hint"]; x.Runs != 3 || x.Hit != 1 || x.AIRunsSeen != 2 || x.AIRunsHit != 1 {
		t.Errorf("a/hint %+v", x)
	}
	if x := st["a/quote"]; x.Runs != 3 || x.Hit != 1 {
		t.Errorf("a/quote (escaped form) %+v", x)
	}
	if x := st["b/hint"]; x.Runs != 1 || x.Hit != 0 || x.AIRunsSeen != 0 {
		t.Errorf("b/hint (a run, no incidents.json) %+v", x)
	}
	if x := st["z/hint"]; x.Runs != 0 {
		t.Errorf("z has no result in any run: %+v", x)
	}
	md := render(arms, nil, "KEY.tsv")
	for _, want := range []string{"## Mechanism markers", "| a | hint | 1/3 | 1/2 |", "| z | hint | no valid run with a result | - |"} {
		if !strings.Contains(md, want) {
			t.Errorf("report lacks %q:\n%s", want, md)
		}
	}
	// Without -marker nothing is added.
	arms2, _ := scoreArms(multi{{"A", d1}}, key, order, defaultPolicy, nil)
	if len(arms2[0].Markers) != 0 || arms2[0].Runs[0].Scenarios[0].Markers != nil || strings.Contains(render(arms2, nil, "K"), "Mechanism markers") {
		t.Error("markers appeared without -marker")
	}
}

// End to end through run(): -marker is repeatable and the JSON carries the version, the consensus fields and the markers.
func TestRunWithMarkerAndConsensusJSON(t *testing.T) {
	dir := mkRun(t, []m{res("a", nil)}, map[string][]m{"a": {at("inc-000001", "web", "2026-01-01T00:00:01Z", concl("ai", "x", "image", "gitops_change"))}})
	key := filepath.Join(t.TempDir(), "KEY.tsv")
	if err := os.WriteFile(key, []byte("id\tW\tW_alt\tO\tO_alt\texpected_action\na\timage\t\tgitops_change\t\treport-only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "o.json")
	md := filepath.Join(t.TempDir(), "o.md")
	if err := run([]string{"-key", key, "-json", out, "-md", md, "-marker", "m1=gitops_change", "-marker", "m2=absent-text", "r=" + dir}, nil); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	for _, want := range []string{`"yardstick": "yardstick-v1"`, `"w_consensus": "image"`, `"w_consensus_ok": true`, `"no_diag": false`, `"consensus_ok"`, `"marker": "m1"`, `"marker": "m2"`, `"scorecard"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("json lacks %s", want)
		}
	}
	if err := run([]string{"-key", key, "-marker", "bad", "r=" + dir}, nil); err == nil {
		t.Error("a malformed -marker must fail")
	}
}
