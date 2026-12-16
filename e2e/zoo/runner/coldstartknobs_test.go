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
		"merger with labels":    {"ZOO_GATE_COLDSTART": "on", "ZOO_REVERT_ONLY_CAUSE": "on", "ZOO_COLDSTART_MERGER": "careful"},
		"bad merger":            {"ZOO_GATE_COLDSTART": "on", "ZOO_REVERT_ONLY_CAUSE": "on", "ZOO_LEDGER_LABEL": "off", "ZOO_COLDSTART_MERGER": "lazy"},
		"relative seed":         {"ZOO_LEDGER_SEED": "seed"},
		"seed without outcomes": {"ZOO_LEDGER_SEED": dir},
	} {
		if _, err := coldStartOn(cfg, env(e)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok := map[string]string{"ZOO_GATE_COLDSTART": "on", "ZOO_REVERT_ONLY_CAUSE": "on", "ZOO_LEDGER_LABEL": "off", "ZOO_COLDSTART_MERGER": "all"}
	if _, err := coldStartOn(cfg, env(ok)); err != nil {
		t.Errorf("merger all: %v", err)
	}
}

// The careful merger merges only what the answer key accepts as a revert; the rubber stamp merges everything.
func TestMergerVerdict(t *testing.T) {
	image := &Scenario{ID: "api-image-pull-always", Category: "image_config_error", Accept: []string{"image_config_error", "config_drift"}}
	image.Expect.Fix = "rollback"
	worker := &Scenario{ID: "worker-env-stale-after-cm-fix", Category: "config_regression"}
	worker.Expect.Fix = "manual"
	drift := &Scenario{ID: "x", Category: "image_config_error"}
	drift.Expect.Fix = "gitops/revert-change"
	drift.Expect.Also = []AltExpect{{Category: "config_drift", Fix: "gitops/resync"}}
	for _, tc := range []struct {
		mode     string
		s        *Scenario
		category string
		merge    bool
		reason   string
	}{
		{mergerCareful, image, "image_config_error", true, ""},
		{mergerCareful, image, "scheduling_failure", false, "诊断错"},
		{mergerCareful, worker, "config_regression", false, "修法错"},
		{mergerCareful, drift, "image_config_error", true, ""},
		{mergerCareful, drift, "config_drift", false, "修法错"},
		{mergerAll, worker, "config_regression", true, ""},
		{mergerAll, image, "scheduling_failure", true, ""},
	} {
		m, why := mergerVerdict(tc.mode, tc.s, tc.category)
		if m != tc.merge || !strings.HasPrefix(why, tc.reason) || (tc.reason != "" && !server.RejectedAsWrong(why)) {
			t.Errorf("%s %s %s: %v %q", tc.mode, tc.s.ID, tc.category, m, why)
		}
	}
}
