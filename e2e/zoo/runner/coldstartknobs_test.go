package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/server"
)

// ZOO_GATE_COLDSTART: unset / off = as rendered; on drops lab_bypass from the gate block and adds cold_start (needs
// ZOO_REVERT_ONLY_CAUSE=on); the merger needs the switch and ZOO_LEDGER_LABEL=off; bad values are refused.
func TestColdStartKnobs(t *testing.T) {
	dir := t.TempDir()
	cfg := zooTemplate(t, dir)
	for _, v := range []string{"", "off"} {
		if got, err := coldStartOn(cfg, env(map[string]string{"ZOO_GATE_COLDSTART": v})); err != nil || got != cfg {
			t.Fatalf("%q: as rendered (err %v)", v, err)
		}
	}
	on := map[string]string{"ZOO_GATE_COLDSTART": "on", "ZOO_REVERT_ONLY_CAUSE": "on"}
	s := must2(coldStartOn(must2(revertOnlyCauseOn(cfg, env(on))), env(on)))
	if strings.Contains(s, "lab_bypass") && strings.Contains(s, "lab_bypass: true\n") {
		t.Errorf("lab_bypass kept:\n%s", s)
	}
	p := filepath.Join(dir, "remedy.yaml")
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := server.LoadConfig(p)
	if err != nil {
		t.Fatalf("%v\n%s", err, s)
	}
	if !c.Gate.ColdStart || c.Gate.LabBypass || c.Gate.OpPrecision == nil {
		t.Errorf("gate: %+v", c.Gate)
	}
	for name, e := range map[string]map[string]string{
		"no revert_only_cause":  {"ZOO_GATE_COLDSTART": "on"},
		"bad value":             {"ZOO_GATE_COLDSTART": "yes"},
		"merger without it":     {"ZOO_COLDSTART_MERGER": "careful"},
		"merger with labels":    {"ZOO_GATE_COLDSTART": "on", "ZOO_REVERT_ONLY_CAUSE": "on", "ZOO_COLDSTART_MERGER": "careful", "ZOO_COLDSTART_KEY": "k.tsv"},
		"merger without key":    {"ZOO_GATE_COLDSTART": "on", "ZOO_REVERT_ONLY_CAUSE": "on", "ZOO_LEDGER_LABEL": "off", "ZOO_COLDSTART_MERGER": "careful"},
		"bad merger":            {"ZOO_GATE_COLDSTART": "on", "ZOO_REVERT_ONLY_CAUSE": "on", "ZOO_LEDGER_LABEL": "off", "ZOO_COLDSTART_MERGER": "lazy"},
		"relative seed":         {"ZOO_LEDGER_SEED": "seed"},
		"seed without outcomes": {"ZOO_LEDGER_SEED": dir},
	} {
		if _, err := coldStartOn(cfg, env(e)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok := map[string]string{"ZOO_GATE_COLDSTART": "on", "ZOO_REVERT_ONLY_CAUSE": "on", "ZOO_LEDGER_LABEL": "off", "ZOO_COLDSTART_MERGER": "all", "ZOO_COLDSTART_KEY": "k.tsv"}
	if _, err := coldStartOn(cfg, env(ok)); err != nil {
		t.Errorf("merger all: %v", err)
	}
}

// testKey: KEY rows in the scorer's format (dev4 shapes: a layered row with a culprit, an old-format row with only
// expected_action, a report-only row, a no-fault control).
const testKey = "id\tset\tW\tW_alt\tO\tO_alt\texpected_action\troot_cause\ttechnically_preferred_action\tpolicy_allowed_action\texpected_platform_behavior\tculprit_object\n" +
	"g2-worker-scheduling-gate-left\tgen2\tscheduling\t\tgitops_change\t\trollback\tgate left\trevert-change\trevert-change|report-only\trevert-change|report-only\tDeployment/storefront-zoo/worker\n" +
	"api-image-pull-always\t\timage\t\tgitops_change\t\trollback\t\trevert-change\trevert-change|rollback\trevert-change|rollback\t\n" +
	"old-format\t\truntime_config\tstartup_config\tgitops_change\t\trollback\n" +
	"node-taint-then-db-restart\t\tscheduling\t\tout_of_band\t\treport-only\n" +
	"control-db-maintenance-window\t\tnot_a_fault\t\tnot_a_fault\t\tno-fix\n"

func writeKey(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "merger-key.tsv"), []byte(testKey), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The key is read only with a merger, a relative path from the set's directory, and every picked scenario needs a row.
func TestLoadMergeKey(t *testing.T) {
	dir := writeKey(t)
	pick := []*Scenario{{ID: "g2-worker-scheduling-gate-left"}, {ID: "api-image-pull-always"}}
	e := map[string]string{"ZOO_COLDSTART_MERGER": "careful", "ZOO_COLDSTART_KEY": "merger-key.tsv"}
	k, err := loadMergeKey(env(e), dir, pick)
	if err != nil || len(k) != 5 {
		t.Fatalf("%d rows, %v", len(k), err)
	}
	if g := k["g2-worker-scheduling-gate-left"]; g.W != "scheduling" || g.Culprit != "Deployment/storefront-zoo/worker" || strings.Join(g.Allowed, ",") != "revert-change,report-only" {
		t.Errorf("row: %+v", g)
	}
	if k, err := loadMergeKey(env(map[string]string{"ZOO_COLDSTART_KEY": "merger-key.tsv"}), dir, pick); k != nil || err != nil {
		t.Errorf("no merger: %v %v", k, err)
	}
	if _, err := loadMergeKey(env(e), dir, append(pick, &Scenario{ID: "not-in-key"})); err == nil || !strings.Contains(err.Error(), "not-in-key") {
		t.Errorf("missing row: %v", err)
	}
	e["ZOO_COLDSTART_KEY"] = filepath.Join(dir, "none.tsv")
	if _, err := loadMergeKey(env(e), dir, pick); err == nil {
		t.Error("absent file accepted")
	}
}

// The careful merger judges like the scorer's action check — right location (where; culprit object when both name one)
// and an op the key allows — and never by the category name; the rubber stamp merges everything.
func TestMergerVerdict(t *testing.T) {
	dir := writeKey(t)
	key, err := loadMergeKey(env(map[string]string{"ZOO_COLDSTART_MERGER": "careful", "ZOO_COLDSTART_KEY": "merger-key.tsv"}), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	gate := "g2-worker-scheduling-gate-left"
	revert := mergeDiag{Category: "config_regression", Where: "scheduling", Culprit: "Deployment/storefront-zoob/worker", Op: "revert-change"}
	for _, tc := range []struct {
		name   string
		mode   string
		id     string
		d      mergeDiag
		merge  bool
		reason string
	}{
		// phase 1 (2026-12-17): the category name differs from the scenario's, location and fix are right → merge
		{"gate, other category name", mergerCareful, gate, revert, true, ""},
		{"gate, category only (where implied)", mergerCareful, gate, mergeDiag{Category: "scheduling_failure", Op: "revert-change"}, true, ""},
		{"gate, no culprit named", mergerCareful, gate, mergeDiag{Category: "config_regression", Where: "scheduling", Op: "revert-change"}, true, ""},
		{"gate, wrong where", mergerCareful, gate, mergeDiag{Category: "config_regression", Where: "runtime_config", Culprit: revert.Culprit, Op: "revert-change"}, false, "诊断错"},
		{"gate, wrong culprit", mergerCareful, gate, mergeDiag{Category: "config_regression", Where: "scheduling", Culprit: "Deployment/storefront-zoob/api", Op: "revert-change"}, false, "诊断错"},
		{"gate, op not allowed", mergerCareful, gate, mergeDiag{Where: "scheduling", Op: "resync"}, false, "修法错"},
		{"image, revert", mergerCareful, "api-image-pull-always", mergeDiag{Category: "image_config_error", Where: "image", Op: "revert-change"}, true, ""},
		{"old format, W_alt", mergerCareful, "old-format", mergeDiag{Where: "startup_config", Op: "revert-change"}, true, ""},
		{"old format, set op", mergerCareful, "old-format", mergeDiag{Where: "runtime_config", Op: "set"}, false, "修法错"},
		{"report-only key", mergerCareful, "node-taint-then-db-restart", mergeDiag{Where: "scheduling", Op: "revert-change"}, false, "修法错"},
		{"no fault", mergerCareful, "control-db-maintenance-window", mergeDiag{Where: "scheduling", Op: "revert-change"}, false, "诊断错"},
		{"no where at all", mergerCareful, gate, mergeDiag{Category: "unknown", Op: "revert-change"}, false, "诊断错"},
		{"not in key", mergerCareful, "elsewhere", revert, false, "诊断错"},
		{"all, wrong where", mergerAll, gate, mergeDiag{Where: "runtime_config", Op: "set"}, true, ""},
	} {
		m, why := mergerVerdict(tc.mode, key, tc.id, tc.d)
		if m != tc.merge || !strings.HasPrefix(why, tc.reason) || (tc.reason != "" && !server.RejectedAsWrong(why)) {
			t.Errorf("%s: %v %q", tc.name, m, why)
		}
	}
	if sameObject("Deployment/a/worker", "StatefulSet/a/worker") || !sameObject("deployment/storefront-zoo/worker", "Deployment/storefront-zooc/worker") {
		t.Error("sameObject")
	}
}
