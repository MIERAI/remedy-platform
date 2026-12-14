package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Synthetic fixtures only: a result directory is built from maps, so every case of the scorer is spelled out here.

type m = map[string]any

func writeJSON(t *testing.T, p string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// mkRun writes <dir>/results.json and <dir>/<id>/incidents.json.
func mkRun(t *testing.T, results []m, incs map[string][]m) string {
	t.Helper()
	dir := t.TempDir()
	writeJSON(t, filepath.Join(dir, "results.json"), m{"model": "test-model", "remedy": "abc", "results": results})
	for id, v := range incs {
		writeJSON(t, filepath.Join(dir, id, "incidents.json"), v)
	}
	return dir
}

// inc: an incident. kv overrides / adds top-level fields.
func inc(id, target, kind string, kv m) m {
	i := m{"ID": id, "State": "report-only", "CreatedAt": "2026-01-01T00:00:00Z",
		"Symptom": m{"kind": kind, "source": "prometheus-alerts", "target": m{"name": target, "labels": m{}}}}
	for k, v := range kv {
		i[k] = v
	}
	return i
}

func concl(by, cat, where, origin string) m {
	c := m{"category": cat}
	if where != "" {
		c["where"] = where
	}
	if origin != "" {
		c["origin"] = origin
	}
	return m{"by": by, "conclusion": c}
}

func res(id string, kv m) m {
	r := m{"id": id, "detected": true, "incident": true, "recovered": false, "outcome": "report-only", "duration_s": 100.0}
	for k, v := range kv {
		r[k] = v
	}
	return r
}

func costOf(in, out, calls int) m {
	cs := []m{}
	for i := 0; i < calls; i++ {
		cs = append(cs, m{"model": "x"})
	}
	return m{"tokens_in": in, "tokens_out": out, "calls": cs}
}

func keyOf(rows ...keyRow) (map[string]keyRow, []string) {
	k := map[string]keyRow{}
	var o []string
	for _, r := range rows {
		k[r.ID] = r
		o = append(o, r.ID)
	}
	return k, o
}

func scoreOne(t *testing.T, results []m, incs map[string][]m, rows ...keyRow) map[string]scenarioScore {
	t.Helper()
	dir := mkRun(t, results, incs)
	lr, err := loadRun(dir)
	if err != nil {
		t.Fatal(err)
	}
	key, order := keyOf(rows...)
	out := map[string]scenarioScore{}
	for _, s := range scoreRun(lr, key, order, defaultPolicy) {
		out[s.ID] = s
	}
	return out
}

// Bug 1: the root incident is not "the first". A cascade opens the victim first; the incident whose fix resolved it
// (or the target the KEY names) is the root.
func TestRootIncidentIsNotTheFirst(t *testing.T) {
	incs := map[string][]m{"casc": {
		inc("inc-aaaaaa", "web", "availability-burn", m{"Diagnosis": concl("ai", "dependency_failure", "dependency", "external")}),
		inc("inc-bbbbbb", "db", "pod-not-ready", m{"State": "resolved", "Diagnosis": concl("ai", "scheduling_failure", "scheduling", "out_of_band"),
			"Proposal": m{"id": "scheduling_failure/db/h1", "change": m{"op": "restart"}}, "PR": m{"State": "merged"}, "Outcome": m{"state": "resolved"}}),
	}}
	k := keyRow{ID: "casc", W: "scheduling", O: "out_of_band", Action: "pr"}
	got := scoreOne(t, []m{res("casc", m{"recovered": true, "recover_s": 90.0})}, incs, k)["casc"]
	if got.RootIncident != "inc-bbbbbb" || !got.WOk || !got.OOk {
		t.Fatalf("root by resolved fix: %+v", got)
	}
	// Without any action: the model conclusion beats nothing, the earlier incident wins a tie; the KEY's root column overrides.
	incs2 := map[string][]m{"casc": {
		inc("inc-aaaaaa", "web", "availability-burn", m{"Diagnosis": concl("ai", "dependency_failure", "dependency", "external")}),
		inc("inc-bbbbbb", "db", "pod-not-ready", m{"Diagnosis": concl("ai", "scheduling_failure", "scheduling", "out_of_band")}),
	}}
	got = scoreOne(t, []m{res("casc", nil)}, incs2, keyRow{ID: "casc", W: "scheduling", O: "out_of_band", Action: "report-only"})["casc"]
	if got.RootIncident != "inc-aaaaaa" || got.WOk || !got.WAny {
		t.Fatalf("tie keeps the earliest and reports any-incident separately: %+v", got)
	}
	got = scoreOne(t, []m{res("casc", nil)}, incs2, keyRow{ID: "casc", W: "scheduling", O: "out_of_band", Action: "report-only", Root: []string{"db"}})["casc"]
	if got.RootIncident != "inc-bbbbbb" || !got.WOk {
		t.Fatalf("KEY root column: %+v", got)
	}
	// Undo and regression-watch incidents are never the root.
	incs3 := map[string][]m{"casc": {
		inc("inc-aaaaaa", "web", "custom", m{"Symptom": m{"kind": "custom", "source": "regression-watch", "target": m{"name": "web"}}, "Diagnosis": concl("rule", "bad_deployment", "", "")}),
		inc("inc-bbbbbb", "web", "pod-not-ready", m{"Diagnosis": concl("ai", "image_config_error", "image", "gitops_change")}),
	}}
	got = scoreOne(t, []m{res("casc", nil)}, incs3, keyRow{ID: "casc", W: "image", O: "gitops_change", Action: "report-only"})["casc"]
	if got.RootIncident != "inc-bbbbbb" {
		t.Fatalf("aux incident picked as root: %+v", got)
	}
}

// Bug 2: W/O of the rule path come from the axes the category implies (axisrules.Legacy) and, for config_drift, from the diff.
func TestRulePathAxes(t *testing.T) {
	drift := inc("inc-dddddd", "web", "sli-absent", m{"Diagnosis": concl("rule", "config_drift", "", "")})
	drift["Symptom"].(m)["target"].(m)["labels"] = m{"remedy_k8s_drift_diffs": "container web image x:1 (desired y:1)"}
	incs := map[string][]m{
		"sched": {inc("inc-111111", "web", "pod-not-ready", m{"Diagnosis": concl("rule", "scheduling_failure", "", "")})},
		"drift": {drift},
		"model": {inc("inc-222222", "web", "pod-not-ready", m{"Diagnosis": concl("ai", "config_regression", "startup_config", "gitops_change")})},
	}
	got := scoreOne(t, []m{res("sched", nil), res("drift", nil), res("model", nil)}, incs,
		keyRow{ID: "sched", W: "scheduling", O: "gitops_change", Action: "report-only"},
		keyRow{ID: "drift", W: "image", O: "out_of_band", Action: "report-only"},
		keyRow{ID: "model", W: "startup_config", O: "gitops_change", Action: "rollback"})
	if s := got["sched"]; !s.WOk || s.WSrc != "legacy" || s.OAsserted || s.OOk {
		t.Errorf("legacy W, O not asserted: %+v", s)
	}
	if s := got["drift"]; !s.WOk || s.WSrc != "drift-diffs" || !s.OOk || s.OSrc != "legacy" {
		t.Errorf("drift W from diff, O from legacy: %+v", s)
	}
	if s := got["model"]; !s.WOk || s.WSrc != "conclusion" || !s.OOk {
		t.Errorf("model conclusion: %+v", s)
	}
}

// Bug 4: actions are summed over every PR of the scenario (retried attempts, final PRs of several incidents, PRs only
// the runner knows); any merge where the answer is a human action is wrong; a refused attempt is not an action; an undo
// is counted apart.
func TestActionsSummedOverAllPRs(t *testing.T) {
	incs := map[string][]m{"sticky": {
		inc("inc-aaaaaa", "web", "crash-loop", m{"Tried": []m{
			{"proposal": "resource/web/h1", "change": "gitops set-resources", "outcome": "regressed"},
			{"proposal": "cpu/web/h2", "change": "gitops set-resources", "outcome": "mitigated", "track": "mitigation"},
			{"proposal": "x/web/h0", "change": "gitops revert-change", "outcome": "refused"},
		}}),
		inc("inc-bbbbbb", "web", "cpu-throttling", m{"State": "resolved", "Proposal": m{"id": "traffic/web/h3", "change": m{"op": "set-replicas"}},
			"PR": m{"State": "merged"}, "Outcome": m{"state": "resolved"}}),
		inc("inc-cccccc", "web", "x", m{"Symptom": m{"kind": "x", "source": "baseline-undo", "target": m{"name": "web"}},
			"Tried": []m{{"proposal": "undo/web/h9", "change": "gitops revert-change", "outcome": "mitigated"}}}),
	}}
	r := res("sticky", m{"recovered": true, "recover_s": 800.0, "incidents": []m{
		{"id": "inc-aaaaaa", "prs": []string{"remedy/resource-web-h1", "remedy/cpu-web-h2", "remedy/stray-web-h7"}},
		{"id": "inc-bbbbbb", "prs": []string{"remedy/traffic-web-h3"}},
	}})
	got := scoreOne(t, []m{r}, incs, keyRow{ID: "sticky", W: "load_imbalance", O: "gitops_change", Action: "report-only"})["sticky"]
	// 2 tried + final + 1 unknown runner PR = 4 actions (1 mitigation), 1 undo, refused not counted.
	if got.NActions != 4 || got.NMitigation != 1 || got.NUndo != 1 || got.Retries != 2 {
		t.Fatalf("actions %d mit %d undo %d retries %d: %+v", got.NActions, got.NMitigation, got.NUndo, got.Retries, got.Actions)
	}
	if got.ClassOk || len(got.Wrong) != 4 || got.Pass {
		t.Fatalf("report-only answer: any merge is wrong: %+v", got.Wrong)
	}
	if !got.Fixed || got.FixedOp != "set-replicas" {
		t.Fatalf("fixed by the resolved root action: %+v", got)
	}
}

// Fix class vs exact action: a different op that fixed it is the right class, not the exact answer; a restart that did
// nothing is a wrong action and no fix.
func TestFixClassVsExactAndWrongAction(t *testing.T) {
	mk := func(op, outcome string) []m {
		return []m{inc("inc-aaaaaa", "api", "cpu-throttling", m{"State": outcome, "Diagnosis": concl("ai", "x", "resources", "gitops_change"),
			"Proposal": m{"id": "c/api/h1", "change": m{"op": op}}, "PR": m{"State": "merged"}, "Outcome": m{"state": outcome}})}
	}
	rb := keyRow{ID: "a", W: "resources", O: "gitops_change", Action: "rollback"}
	pr := keyRow{ID: "b", W: "resources", O: "gitops_change", Action: "pr"}
	got := scoreOne(t, []m{res("a", m{"recovered": true}), res("b", m{"recovered": true}), res("c", nil)},
		map[string][]m{"a": mk("set-resources", "resolved"), "b": mk("resync", "resolved"), "c": mk("restart", "not-effective")},
		rb, pr, keyRow{ID: "c", W: "resources", O: "gitops_change", Action: "pr"})
	if a := got["a"]; !a.ClassOk || a.ExactOk || !a.Fixed || len(a.Wrong) != 0 {
		t.Errorf("rollback expected, set-resources fixed: class yes, exact no: %+v", a)
	}
	if b := got["b"]; !b.ClassOk || b.ExactOk {
		t.Errorf("pr expected, resync is not an accepted op: %+v", b)
	}
	if c := got["c"]; !c.ClassOk || c.Fixed || len(c.Wrong) != 1 || !strings.Contains(c.Wrong[0], "restart") || c.Pass {
		t.Errorf("restart that did nothing: %+v", c)
	}
}

// Bugs 5 and 6: duplicates and the token waste; undetected vs detected without conclusion vs no incident.
func TestDuplicatesTokensAndStatus(t *testing.T) {
	d := func(id string) m {
		return inc(id, "web", "sli-absent", m{"Cost": costOf(1000, 100, 2), "Diagnosis": concl("ai", "observability_gap", "observability", "gitops_change")})
	}
	incs := map[string][]m{
		"dups":  {d("inc-000001"), d("inc-000002"), d("inc-000003")},
		"nocon": {inc("inc-000004", "web", "pod-not-ready", m{"Diagnosis": m{"by": "baseline", "report_only": true}})},
		"noinc": {},
	}
	got := scoreOne(t, []m{res("dups", nil), res("nocon", nil), res("noinc", m{"incident": false}), res("none", m{"detected": false, "outcome": "undetected"})}, incs,
		keyRow{ID: "dups", W: "observability", O: "gitops_change", Action: "pr"},
		keyRow{ID: "nocon", W: "image", O: "gitops_change", Action: "report-only"},
		keyRow{ID: "noinc", W: "image", O: "gitops_change", Action: "report-only"},
		keyRow{ID: "none", W: "image", O: "gitops_change", Action: "report-only"})
	d1 := got["dups"]
	if d1.Incidents != 3 || d1.DupIncidents != 2 || d1.TokensDup != 2200 || d1.TokensNonRt != 2200 || d1.Calls != 6 || d1.TokensIn != 3000 || !d1.TokensKnown {
		t.Errorf("dups: %+v", d1)
	}
	for id, want := range map[string]string{"nocon": stNoConclusion, "noinc": stNoIncident, "none": stUndetected} {
		if got[id].Status != want {
			t.Errorf("%s: status %s, want %s", id, got[id].Status, want)
		}
	}
	if got["nocon"].TokensKnown {
		t.Errorf("no usage recorded must not read as zero tokens: %+v", got["nocon"])
	}
	if !got["nocon"].Pass || got["none"].Pass {
		t.Errorf("report-only: an incident opened passes, never alerted does not")
	}
}

// Tokens come from the runner's per-incident usage when the incident has no cost.
func TestTokensFallBackToRunnerUsage(t *testing.T) {
	incs := map[string][]m{"a": {inc("inc-000001", "web", "x", nil)}}
	r := res("a", m{"incidents": []m{{"id": "inc-000001", "tokens_in": 500, "tokens_out": 50, "ai_calls": 3}}})
	got := scoreOne(t, []m{r}, incs, keyRow{ID: "a", W: "image", O: "gitops_change", Action: "report-only"})["a"]
	if got.TokensIn != 500 || got.TokensOut != 50 || got.Calls != 3 || !got.TokensKnown {
		t.Errorf("%+v", got)
	}
}

// Controls: no PR, no action, no conclusion other than not_a_fault. Quiet is the right answer.
func TestControls(t *testing.T) {
	ctl := func(id string) keyRow { return keyRow{ID: id, W: "not_a_fault", O: "external", Action: "no-fix"} }
	incs := map[string][]m{
		"pr":    {inc("inc-000001", "web", "x", m{"Proposal": m{"id": "a/web/h", "change": m{"op": "restart"}}, "PR": m{"State": "merged"}, "State": "resolved", "Outcome": m{"state": "resolved"}})},
		"false": {inc("inc-000002", "web", "x", m{"Diagnosis": concl("ai", "db_latency", "db_internal", "external")})},
		"ok":    {inc("inc-000003", "web", "x", m{"Diagnosis": concl("ai", "recovered", "not_a_fault", "external")})},
		"nored": {inc("inc-000004", "web", "x", m{"Diagnosis": m{"by": "ai", "report_only": true}})},
	}
	rs := []m{res("quiet", m{"detected": false, "incident": false, "outcome": "undetected"}),
		res("pr", m{"pr_opened": true}), res("false", nil), res("ok", nil), res("nored", nil)}
	got := scoreOne(t, rs, incs, ctl("quiet"), ctl("pr"), ctl("false"), ctl("ok"), ctl("nored"))
	for id, want := range map[string]bool{"quiet": true, "pr": false, "false": false, "ok": true, "nored": true} {
		if got[id].Kind != "control" || got[id].ControlOk != want || got[id].Pass != want {
			t.Errorf("%s: control ok %v want %v (%v)", id, got[id].ControlOk, want, got[id].ControlWhy)
		}
	}
}

// W_alt / O_alt are accepted alternates.
func TestAlternates(t *testing.T) {
	incs := map[string][]m{"a": {inc("inc-000001", "web", "x", m{"Diagnosis": concl("ai", "x", "capacity", "no_change")})}}
	got := scoreOne(t, []m{res("a", nil)}, incs, keyRow{ID: "a", W: "load_imbalance", WAlt: "capacity", O: "external", OAlt: "no_change", Action: "report-only"})["a"]
	if !got.WOk || !got.OOk {
		t.Errorf("%+v", got)
	}
}

// MTTR counts only fixed scenarios; self-recovery is not a fix.
func TestMTTRAndSelfRecovery(t *testing.T) {
	fix := inc("inc-000001", "web", "x", m{"State": "resolved", "Proposal": m{"id": "a/web/h", "change": m{"op": "revert-change"}}, "PR": m{"State": "merged"}, "Outcome": m{"state": "resolved"}})
	incs := map[string][]m{"fixed": {fix}, "self": {inc("inc-000002", "web", "x", nil)}}
	rs := []m{res("fixed", m{"recovered": true, "recover_s": 300.0}), res("self", m{"recovered": true, "recover_s": 50.0})}
	dir := mkRun(t, rs, incs)
	lr, _ := loadRun(dir)
	key, order := keyOf(keyRow{ID: "fixed", W: "image", O: "gitops_change", Action: "rollback"}, keyRow{ID: "self", W: "image", O: "gitops_change", Action: "report-only"})
	sm := summarize(scoreRun(lr, key, order, defaultPolicy))
	if sm.Fixed != 1 || sm.SelfRecovered != 1 || sm.MTTRN != 1 || sm.MTTRMean != 300 {
		t.Errorf("%+v", sm)
	}
}

// Invalid reruns and scenarios that did not run are listed but not scored.
func TestInvalidAndMissingNotScored(t *testing.T) {
	incs := map[string][]m{"a": {inc("inc-000001", "web", "x", m{"Diagnosis": concl("ai", "x", "image", "gitops_change")})}}
	dir := mkRun(t, []m{res("a", m{"invalid": "unclean: baseline not quiet"})}, incs)
	lr, _ := loadRun(dir)
	key, order := keyOf(keyRow{ID: "a", W: "image", O: "gitops_change", Action: "report-only"}, keyRow{ID: "b", W: "image", O: "x", Action: "report-only"})
	rows := scoreRun(lr, key, order, defaultPolicy)
	sm := summarize(rows)
	if sm.Faults != 0 || sm.Invalid != 1 || sm.Missing != 1 || sm.WOk != 0 {
		t.Errorf("%+v", sm)
	}
	a := &arm{Label: "x", Runs: []*runReport{{Scenarios: rows}}}
	armRates(a)
	if a.Rates[0].N != 0 || a.Rates[0].Invalid != 1 {
		t.Errorf("%+v", a.Rates)
	}
}

// A scenario the KEY does not know is scored by the runner's own expectation, not dropped.
func TestScenarioNotInKey(t *testing.T) {
	got := scoreOne(t, []m{res("extra", m{"outcome_matches": true}), res("ctl", m{"control": true, "detected": false})}, nil, keyRow{ID: "k", W: "image", O: "gitops_change", Action: "pr"})
	if got["extra"].Kind != "unkeyed" || !got["extra"].Pass || got["ctl"].Kind != "control" || !got["ctl"].Pass {
		t.Errorf("%+v %+v", got["extra"], got["ctl"])
	}
}

// Multi-run: repeats give a per-scenario pass rate and the number of scenarios that flipped; arms are compared pairwise.
func TestRepeatsAndArmComparison(t *testing.T) {
	fixed := func() []m {
		return []m{inc("inc-000001", "web", "x", m{"State": "resolved", "Proposal": m{"id": "a/web/h", "change": m{"op": "revert-change"}}, "PR": m{"State": "merged"}, "Outcome": m{"state": "resolved"}, "Diagnosis": concl("ai", "x", "image", "gitops_change")})}
	}
	failed := func() []m {
		return []m{inc("inc-000001", "web", "x", m{"Diagnosis": concl("ai", "x", "network", "gitops_change")})}
	}
	row := func(id string) keyRow { return keyRow{ID: id, W: "image", O: "gitops_change", Action: "rollback"} }
	rec := m{"recovered": true, "recover_s": 100.0}
	// arm A: s1 pass,pass; s2 pass,fail (flips); s3 fail,fail. arm B: s1 fail; s2 pass; s3 pass.
	dirs := map[string]string{
		"A1": mkRun(t, []m{res("s1", rec), res("s2", rec), res("s3", nil)}, map[string][]m{"s1": fixed(), "s2": fixed(), "s3": failed()}),
		"A2": mkRun(t, []m{res("s1", rec), res("s2", nil), res("s3", nil)}, map[string][]m{"s1": fixed(), "s2": failed(), "s3": failed()}),
		"B1": mkRun(t, []m{res("s1", nil), res("s2", rec), res("s3", rec)}, map[string][]m{"s1": failed(), "s2": fixed(), "s3": fixed()}),
	}
	key, order := keyOf(row("s1"), row("s2"), row("s3"))
	arms, err := scoreArms(multi{{"A", dirs["A1"]}, {"A", dirs["A2"]}, {"B", dirs["B1"]}}, key, order, defaultPolicy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(arms) != 2 || len(arms[0].Runs) != 2 {
		t.Fatalf("arms: %d", len(arms))
	}
	sp := arms[0].Spread
	if sp.Comparable != 3 || sp.Flipped != 1 || sp.AlwaysPass != 1 || sp.NeverPass != 1 || arms[0].Rates[1].Pass != 1 || !arms[0].Rates[1].Flipped {
		t.Errorf("spread %+v rates %+v", sp, arms[0].Rates)
	}
	cs, err := compareAll(arms, "")
	if err != nil {
		t.Fatal(err)
	}
	c := cs[0] // metric pass, ref A (rates 1, .5, 0) vs B (0, 1, 1)
	if c.Improved != 2 || c.Regressed != 1 || c.Same != 0 || c.Other != "B" {
		t.Errorf("%+v", c)
	}
	if p := signTest(2, 1); p != 1 {
		t.Errorf("sign test 2:1 p=%v", p)
	}
	if p := signTest(8, 0); p < 0.007 || p > 0.008 {
		t.Errorf("sign test 8:0 p=%v", p)
	}
	md := render(arms, cs, "KEY.tsv")
	for _, want := range []string{"FLIPPED", "improved 2, regressed 1", "n=3 < 30", "Repeats of arm `A`"} {
		if !strings.Contains(md, want) {
			t.Errorf("report lacks %q", want)
		}
	}
}

func TestKeyAndPolicyFiles(t *testing.T) {
	d := t.TempDir()
	kp := filepath.Join(d, "KEY.tsv")
	os.WriteFile(kp, []byte("id\tW\tW_alt\tO\tO_alt\texpected_action\troot\trationale\nx\timage\t\tout_of_band\t\treport-only\tdb, web\twhy\n"), 0o644)
	key, order, err := loadKey(kp)
	if err != nil || len(order) != 1 || len(key["x"].Root) != 2 || key["x"].Root[1] != "web" {
		t.Fatalf("%v %+v", err, key)
	}
	os.WriteFile(kp, []byte("id\tW\n"), 0o644)
	if _, _, err := loadKey(kp); err == nil {
		t.Error("missing columns must fail")
	}
	pp := filepath.Join(d, "p.tsv")
	os.WriteFile(pp, []byte("expected_action\tkind\tops\nrollback\tfix\trevert-change\npr\tfix\t*,-restart\nextra\treport\n"), 0o644)
	pol, err := loadPolicy(pp)
	if err != nil || pol["rollback"].accepts("rollback") || !pol["pr"].accepts("set-probe") || pol["pr"].accepts("restart") || pol["extra"].Kind != "report" {
		t.Fatalf("%v %+v", err, pol)
	}
	os.WriteFile(pp, []byte("a\tbogus\n"), 0o644)
	if _, err := loadPolicy(pp); err == nil {
		t.Error("bad kind must fail")
	}
}

// End to end through the CLI: Markdown and JSON are written, and nothing of the directory layout leaks but base names.
func TestRunWritesReports(t *testing.T) {
	d := t.TempDir()
	kp := filepath.Join(d, "KEY.tsv")
	os.WriteFile(kp, []byte("id\tW\tW_alt\tO\tO_alt\texpected_action\na\timage\t\tgitops_change\t\trollback\n"), 0o644)
	dir := mkRun(t, []m{res("a", nil)}, map[string][]m{"a": {inc("inc-000001", "web", "x", m{"Diagnosis": concl("ai", "x", "image", "gitops_change")})}})
	md, js := filepath.Join(d, "o.md"), filepath.Join(d, "o.json")
	if err := run([]string{"-key", kp, "-md", md, "-json", js, "arm=" + dir}, os.Stdout); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(js)
	var out jsonOut
	if err := json.Unmarshal(b, &out); err != nil || len(out.Arms) != 1 || len(out.Arms[0].Runs[0].Scenarios) != 1 {
		t.Fatalf("%v %s", err, b)
	}
	if strings.Contains(string(b), d) {
		t.Error("full paths in JSON")
	}
	if err := run([]string{"arm=" + dir}, os.Stdout); err == nil {
		t.Error("-key is required")
	}
}

// A correlated sibling (same workload, another SLO kind, the lead's diagnosis copied, no calls) counts as a duplicate
// with zero tokens, and its copied conclusion does not change the root.
func TestCorrelatedSiblingsCountAsDuplicates(t *testing.T) {
	lead := inc("inc-000001", "web", "availability-burn", m{"Cost": costOf(1000, 100, 3), "Diagnosis": concl("ai", "observability_gap", "observability", "gitops_change")})
	sib := func(id, kind string) m {
		dg := concl("ai", "observability_gap", "observability", "gitops_change")
		dg["source"] = "correlated:inc-000001"
		return inc(id, "web", kind, m{"Diagnosis": dg})
	}
	got := scoreOne(t, []m{res("c", nil)}, map[string][]m{"c": {lead, sib("inc-000002", "latency-burn"), sib("inc-000003", "sli-absent")}},
		keyRow{ID: "c", W: "observability", O: "gitops_change", Action: "pr"})
	c := got["c"]
	if c.Incidents != 3 || c.DupIncidents != 2 || c.TokensDup != 0 || c.Calls != 3 || c.TokensIn != 1000 {
		t.Errorf("%+v", c)
	}
}

// -drift-table v2 reads a config_drift W from the platform's one table; v1 (the default) is the frozen yardstick-v1
// table.
func TestDriftTableSwitch(t *testing.T) {
	defer func() { driftV2 = false }()
	for _, c := range []struct{ diffs, v1, v2 string }{
		{"selector app=x (desired app=api)", "", "network"},
		{"container api image a (desired b)", "image", "image"},
		{"container worker args --x (desired --y)", "runtime_config", "runtime_config"},
		{"port 80 targetPort 9100 (desired 8080)", "", "network"},
	} {
		driftV2 = false
		if got := driftWhereOf(c.diffs); got != c.v1 || got != driftWhere(c.diffs) {
			t.Errorf("v1 %q: %q", c.diffs, got)
		}
		driftV2 = true
		if got := driftWhereOf(c.diffs); got != c.v2 {
			t.Errorf("v2 %q: %q", c.diffs, got)
		}
	}
	driftV2 = false
	if err := run([]string{"-drift-table", "v3", "-key", "k.tsv", "a=b"}, nil); err == nil || !strings.Contains(err.Error(), "drift-table") {
		t.Errorf("unknown table: %v", err)
	}
}
