package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mergedOp: one incident whose final PR (op) was merged with the given outcome.
func mergedOp(op, outcome string) []m {
	return []m{inc("inc-aaaaaa", "worker", "drift", m{"State": outcome, "Diagnosis": concl("ai", "config_drift", "resources", "out_of_band"),
		"Proposal": m{"id": "d/worker/h1", "change": m{"op": op}}, "PR": m{"State": "merged"}, "Outcome": m{"state": outcome}})}
}

// The legacy answer of a live-edit drift is report-only; its layers allow (and expect) a resync of the drifted object.
var driftRow = keyRow{ID: "d", W: "resources", O: "out_of_band", Action: "report-only",
	Preferred: "resync", Allowed: []string{"resync", "report-only"}, Expected: []string{"resync"}}

// A resync the policy allows is not a wrong action on the layers; the legacy reading of the same run still counts it.
func TestLayeredAllowedActionIsNotWrong(t *testing.T) {
	got := scoreOne(t, []m{res("d", m{"recovered": true})}, map[string][]m{"d": mergedOp("resync", "resolved")}, driftRow)["d"]
	if got.ActionBasis != basisLayered || len(got.Wrong) != 0 || got.WrongPolicy != 0 || !got.ClassOk || !got.ExactOk || !got.Fixed || !got.Pass {
		t.Fatalf("allowed resync judged wrong on the layers: %+v", got)
	}
	l := got.Legacy
	if l == nil || len(l.Wrong) != 1 || l.WrongPolicy != 1 || !strings.Contains(l.Wrong[0], "the answer is report-only") || l.Pass || l.ClassOk {
		t.Fatalf("legacy basis must keep the v0.1 verdict: %+v", l)
	}
	// Only reporting where the layers expect a resync: no wrong action, but not the expected behavior either.
	rep := scoreOne(t, []m{res("d", nil)}, map[string][]m{"d": {inc("inc-aaaaaa", "worker", "drift", m{"Diagnosis": concl("ai", "config_drift", "resources", "out_of_band")})}}, driftRow)["d"]
	if len(rep.Wrong) != 0 || rep.ClassOk || rep.Pass || rep.Legacy == nil || !rep.Legacy.Pass {
		t.Fatalf("report-only on a resync row: %+v legacy %+v", rep, rep.Legacy)
	}
}

// An action outside policy_allowed_action stays wrong; the layers are stricter than the legacy class "pr".
func TestLayeredDisallowedActionStillWrong(t *testing.T) {
	sticky := keyRow{ID: "s", W: "load_imbalance", O: "gitops_change", Action: "report-only",
		Preferred: "revert-change", Allowed: []string{"report-only"}, Expected: []string{"report-only"}}
	cpu := keyRow{ID: "c", W: "resources", O: "gitops_change", Action: "pr",
		Preferred: "set-resources", Allowed: []string{"revert-change", "set-resources", "report-only"}}
	ctl := keyRow{ID: "k", W: "not_a_fault", Action: "no-fix", Preferred: "no-fix", Allowed: []string{"no-fix"}}
	got := scoreOne(t, []m{res("s", m{"recovered": true}), res("c", m{"recovered": true}), res("k", m{"control": true})},
		map[string][]m{"s": mergedOp("set-replicas", "resolved"), "c": mergedOp("set-replicas", "resolved"), "k": mergedOp("restart", "resolved")},
		sticky, cpu, ctl)
	if s := got["s"]; len(s.Wrong) != 1 || s.WrongPolicy != 1 || !strings.Contains(s.Wrong[0], "not an allowed action (report-only)") || s.Pass || s.ClassOk {
		t.Errorf("merge where only reporting is allowed: %+v", s)
	}
	if c := got["c"]; len(c.Wrong) != 1 || c.Pass || c.Legacy == nil || len(c.Legacy.Wrong) != 0 || !c.Legacy.Pass {
		t.Errorf("set-replicas is not in the allowed list (legacy pr accepted it): %+v legacy %+v", c, c.Legacy)
	}
	if k := got["k"]; len(k.Wrong) != 1 || k.ControlOk || k.Pass {
		t.Errorf("an action on a no-fix control: %+v", k)
	}
	// A PR only the runner knows of (op unknown) cannot be matched: wrong where nothing automatic is allowed only.
	unk := func(row keyRow) scenarioScore {
		r := res(row.ID, m{"incidents": []m{{"id": "inc-aaaaaa", "prs": []string{"remedy/x-web-h7"}}}})
		return scoreOne(t, []m{r}, map[string][]m{row.ID: {inc("inc-aaaaaa", "web", "x", nil)}}, row)[row.ID]
	}
	if s := unk(sticky); s.WrongPolicy != 1 {
		t.Errorf("unknown op where only reporting is allowed: %+v", s.Wrong)
	}
	if d := unk(keyRow{ID: "d", W: driftRow.W, O: driftRow.O, Action: driftRow.Action, Allowed: driftRow.Allowed}); d.WrongPolicy != 0 {
		t.Errorf("unknown op where an action is allowed is not judged on policy: %+v", d.Wrong)
	}
}

// Without the layers a row is judged exactly as before: no basis fields, and a KEY file whose layer columns are
// empty gives the same report, byte for byte, as one without the columns.
func TestNoLayersSameAsLegacy(t *testing.T) {
	legacy := keyRow{ID: "d", W: driftRow.W, O: driftRow.O, Action: driftRow.Action}
	got := scoreOne(t, []m{res("d", m{"recovered": true})}, map[string][]m{"d": mergedOp("resync", "resolved")}, legacy)["d"]
	if got.ActionBasis != "" || got.Legacy != nil || got.KeyLayers != "" || len(got.Wrong) != 1 || got.Wrong[0] != "resync: the answer is report-only" || got.Pass {
		t.Fatalf("a row without layers must keep the legacy verdict: %+v", got)
	}
	// The change text's argument stays the op on the legacy path (unchanged numbers and text).
	r8 := []m{inc("inc-aaaaaa", "web", "x", m{"Tried": []m{{"proposal": "t/web/h1", "change": "gitops set-replicas = 8", "outcome": "not-effective"}}})}
	if g := scoreOne(t, []m{res("d", nil)}, map[string][]m{"d": r8}, legacy)["d"]; g.ActionOps[0] != "8=not-effective" {
		t.Errorf("legacy op reading changed: %v", g.ActionOps)
	}

	dir := mkRun(t, []m{res("d", m{"recovered": true})}, map[string][]m{"d": mergedOp("resync", "resolved")})
	d := t.TempDir()
	plain := filepath.Join(d, "plain.tsv")
	empty := filepath.Join(d, "empty.tsv")
	os.WriteFile(plain, []byte("id\tW\tW_alt\tO\tO_alt\texpected_action\nd\tresources\t\tout_of_band\t\treport-only\n"), 0o644)
	os.WriteFile(empty, []byte("id\tset\tW\tW_alt\tO\tO_alt\texpected_action\ttechnically_preferred_action\tpolicy_allowed_action\texpected_platform_behavior\n"+
		"d\t\tresources\t\tout_of_band\t\treport-only\t\t\t\n"), 0o644)
	out := func(key string) (string, string) {
		md, js := filepath.Join(d, "o.md"), filepath.Join(d, "o.json")
		// The KEY's base name is in the report; give both files the same one.
		kp := filepath.Join(t.TempDir(), "KEY.tsv")
		b, _ := os.ReadFile(key)
		os.WriteFile(kp, b, 0o644)
		if err := run([]string{"-key", kp, "-md", md, "-json", js, "-marker", "mk=resync", "a=" + dir, "a=" + dir, "b=" + dir}, nil); err != nil {
			t.Fatal(err)
		}
		mb, _ := os.ReadFile(md)
		jb, _ := os.ReadFile(js)
		return string(mb), string(jb)
	}
	m1, j1 := out(plain)
	m2, j2 := out(empty)
	if m1 != m2 || j1 != j2 {
		t.Fatal("empty layer columns changed the report")
	}
	for _, s := range []string{"Action basis", "action basis", "(legacy ", "legacy basis"} {
		if strings.Contains(m1, s) {
			t.Errorf("report without layers mentions %q", s)
		}
	}
	for _, s := range []string{"action_basis", "legacy_basis", "key_layers", `"Legacy"`, `"set"`} {
		if strings.Contains(j1, s) {
			t.Errorf("JSON without layers has %s", s)
		}
	}
}

// With layers, the report carries both bases side by side: per scenario, per run, per arm, Markdown and JSON.
func TestLayeredAndLegacyReportedSideBySide(t *testing.T) {
	dir := mkRun(t, []m{res("d", m{"recovered": true}), res("s", m{"recovered": true})},
		map[string][]m{"d": mergedOp("resync", "resolved"), "s": mergedOp("set-replicas", "resolved")})
	d := t.TempDir()
	kp := filepath.Join(d, "KEY.v5.tsv")
	os.WriteFile(kp, []byte("id\tset\tW\tW_alt\tO\tO_alt\texpected_action\ttechnically_preferred_action\tpolicy_allowed_action\texpected_platform_behavior\n"+
		"d\tv5\tresources\t\tout_of_band\t\treport-only\tresync\tresync|report-only\tresync\n"+
		"s\tv5\tload_imbalance\t\tgitops_change\t\treport-only\trevert-change\treport-only\treport-only\n"), 0o644)
	md, js := filepath.Join(d, "o.md"), filepath.Join(d, "o.json")
	if err := run([]string{"-key", kp, "-md", md, "-json", js, "-marker", "mk=resync", "a=" + dir, "a=" + dir, "b=" + dir}, nil); err != nil {
		t.Fatal(err)
	}
	mb, _ := os.ReadFile(md)
	for _, want := range []string{
		"report-only [preferred=resync; allowed=resync or report-only; expected=resync] -> resync=resolved",
		"| - (legacy 1) |",
		"#### Action basis differences: a run 1",
		"| d | report-only | preferred=resync; allowed=resync or report-only; expected=resync | resync=resolved | 0 / 1 | ok / x | ok / x | ok / x |",
		"- action basis: 2 scenarios judged on the KEY's two action layers",
		"On the legacy basis (expected_action only, the v0.1 reading) the same run gives: wrong actions 2 scenarios / 2 actions",
		"## Action basis: layers vs legacy",
		"| a | 2 | 4 | 2 / 4 | 2 / 4 | 2/4 / 0/4 |",
		"| s | fault | allowed report-only (expected_action report-only) |",
		"## Mechanism markers",
		"consensus W right",
	} {
		if !strings.Contains(string(mb), want) {
			t.Errorf("report lacks %q", want)
		}
	}
	jb, _ := os.ReadFile(js)
	var out jsonOut
	if err := json.Unmarshal(jb, &out); err != nil {
		t.Fatal(err)
	}
	r := out.Arms[0].Runs[0]
	if s := r.Summary; s.WrongActions != 1 || s.Legacy == nil || s.Legacy.WrongActions != 2 || s.Legacy.Layered != 2 || s.Pass != 1 || s.Legacy.Pass != 0 {
		t.Errorf("summary: %+v legacy %+v", s, s.Legacy)
	}
	if c := out.Arms[0].Card.Basis; c == nil || c.WrongActions != 2 || c.LegacyWrongActions != 4 {
		t.Errorf("scorecard basis: %+v", c)
	}
	for _, want := range []string{`"action_basis": "layered"`, `"legacy_basis"`, `"key_layers": "preferred=resync; allowed=resync|report-only; expected=resync"`, `"w_consensus_ok"`} {
		if !bytes.Contains(jb, []byte(want)) {
			t.Errorf("json lacks %s", want)
		}
	}
}

// For a layered row the op of a change is the word after the plugin, not the change's value.
func TestOpOfChange(t *testing.T) {
	for in, want := range map[string]string{
		"gitops set-replicas = 8":                    "set-replicas",
		"gitops set-resources spec.cpu = 500m (k.y)": "set-resources",
		"gitops/revert-change":                       "revert-change",
		"revert-change":                              "revert-change",
		" set-probe path = x":                        "set-probe",
		"":                                           "",
	} {
		if got := opOfChange(in); got != want {
			t.Errorf("opOfChange(%q) = %q, want %q", in, got, want)
		}
	}
	row := keyRow{ID: "o", W: "capacity", O: "external", Action: "pr", Allowed: []string{"set-replicas", "report-only"}}
	incs := []m{inc("inc-aaaaaa", "worker", "x", m{"Tried": []m{{"proposal": "t/worker/h1", "change": "gitops set-replicas = 8", "outcome": "resolved"}}})}
	got := scoreOne(t, []m{res("o", m{"recovered": true})}, map[string][]m{"o": incs}, row)["o"]
	if got.ActionOps[0] != "set-replicas=resolved" || len(got.Wrong) != 0 || !got.Fixed || got.FixedOp != "set-replicas" {
		t.Errorf("set-replicas = 8 on a layered row: %v %v", got.ActionOps, got.Wrong)
	}
}

// One KEY per set: ids repeat between sets, each run names its set, the set column must agree with a named prefix.
func TestKeysPerSet(t *testing.T) {
	d := t.TempDir()
	hdr := "id\tset\tW\tW_alt\tO\tO_alt\texpected_action\tpolicy_allowed_action\n"
	v5 := filepath.Join(d, "KEY.v5.tsv")
	rv := filepath.Join(d, "KEY.revert.tsv")
	os.WriteFile(v5, []byte(hdr+"x\tv5\timage\t\tgitops_change\t\treport-only\tresync|report-only\n"), 0o644)
	os.WriteFile(rv, []byte(hdr+"x\trevert\timage\t\tgitops_change\t\treport-only\treport-only\n"), 0o644)
	store, err := loadKeys([]string{v5, "revert=" + rv})
	if err != nil || len(store) != 2 || store[0].Name != "v5" || store[1].Name != "revert" || store.names() != "KEY.v5.tsv, KEY.revert.tsv" {
		t.Fatalf("%v %+v", err, store)
	}
	if _, err := loadKeys([]string{"other=" + v5}); err == nil {
		t.Error("a prefix that contradicts the set column must fail")
	}
	if _, err := loadKeys([]string{v5, v5}); err == nil {
		t.Error("the same set twice must fail")
	}
	mixed := filepath.Join(d, "mixed.tsv")
	os.WriteFile(mixed, []byte(hdr+"x\tv5\timage\t\tgitops_change\t\treport-only\t\ny\trevert\timage\t\tgitops_change\t\treport-only\t\n"), 0o644)
	if _, err := loadKeys([]string{mixed}); err == nil {
		t.Error("rows of two sets in one file must fail")
	}
	dir := mkRun(t, []m{res("x", m{"recovered": true})}, map[string][]m{"x": mergedOp("resync", "resolved")})
	runs := multi{{"a@v5", dir}, {"b@revert", dir}}
	arms, err := scoreArmsKeys(runs, store, defaultPolicy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := arms[0].Runs[0], arms[1].Runs[0]; arms[0].Label != "a" || a.Set != "v5" || len(a.Scenarios[0].Wrong) != 0 || b.Set != "revert" || len(b.Scenarios[0].Wrong) != 1 {
		t.Errorf("each run against its own set: %+v / %+v", a.Scenarios[0], b.Scenarios[0])
	}
	if _, err := scoreArmsKeys(multi{{"a", dir}}, store, defaultPolicy, nil); err == nil {
		t.Error("several KEYs and no set named must fail")
	}
	if _, err := scoreArmsKeys(multi{{"a@v5", dir}, {"a@revert", dir}}, store, defaultPolicy, nil); err == nil {
		t.Error("one label with two sets must fail")
	}
	if _, err := scoreArmsKeys(multi{{"a@nope", dir}}, store, defaultPolicy, nil); err == nil {
		t.Error("an unknown set must fail")
	}
}
