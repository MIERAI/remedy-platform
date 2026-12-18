package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/server"
)

// optionOn: whether c turns on an option-status switch a knob of this file still writes (options have no On check in
// the registry: observability_gap became an option on 2026-12-17).
var optionOn = map[string]func(*server.Config) bool{
	"observability_gap": func(c *server.Config) bool { return c.ObsGap != nil },
}

// switchOn: the registry's own test of whether c turns the switch key on (server.Switches).
func switchOn(t *testing.T, c *server.Config, key string) bool {
	t.Helper()
	for _, s := range server.Switches {
		if s.Key == key {
			if s.On == nil {
				on, ok := optionOn[key]
				if !ok {
					t.Fatalf("switch %s has no On check and no optionOn entry", key)
				}
				return on(c)
			}
			return s.On(c)
		}
	}
	t.Fatalf("switch %s not in the registry", key)
	return false
}

func loadRendered(t *testing.T, dir, s string) *server.Config {
	t.Helper()
	p := filepath.Join(dir, "remedy.yaml")
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := server.LoadConfig(p)
	if err != nil {
		t.Fatalf("%v\n%s", err, s)
	}
	return c
}

// Every knob of the switch measurement (the 7 of switchknobs.go and the older ones for differential, dep_localization
// and arbitration): on the zoo template, the knob
// turns its registry switch on (as `remedy switches` decides it) and no other unverified switch changes; unset leaves
// the template byte for byte; the two switches the template already has go off with off.
func TestSwitchKnobsRender(t *testing.T) {
	dir := t.TempDir()
	cfg := zooTemplate(t, dir)
	apply := func(s string, e func(string) string) (string, error) {
		var err error
		for _, f := range []func(string, func(string) string) (string, error){noaiFixesOn, switchKnobsOn, arbitrationOn} {
			if s, err = f(s, e); err != nil {
				return "", err
			}
		}
		return s, nil
	}
	if got, err := apply(cfg, env(nil)); err != nil || got != cfg {
		t.Fatalf("unset changed the config (%v)", err)
	}
	for _, v := range []string{"", "off"} {
		m := map[string]string{"ZOO_RESTART_REPEAT": v, "ZOO_RESTART_INTENSITY": v, "ZOO_RESTART_STORM": v, "ZOO_PARTIAL_REVERT": v, "ZOO_OBS_GAP": v, "ZOO_DEAD_LETTER": v, "ZOO_INTAKE_MERGE": v, "ZOO_INTAKE_STORM": v, "ZOO_REVERT_REVIEW": v}
		if got, err := switchKnobsOn(cfg, env(m)); err != nil || got != cfg {
			t.Fatalf("%q changed the config (%v)", v, err)
		}
	}
	base := loadRendered(t, dir, cfg)
	baseOn := map[string]bool{}
	for _, s := range server.Switches {
		if s.Status == server.SwitchUnverified {
			baseOn[s.Key] = s.On(base)
		}
	}
	for _, k := range []string{"gate.op_precision", "horizontal_scan"} {
		if !baseOn[k] {
			t.Errorf("the zoo template no longer turns %s on: its knob's off arm compares nothing", k)
		}
	}
	also := map[string]string{"ZOO_DEAD_LETTER": "dead_letter"} // the block of dead_letter.max_failures is the intake part's switch too
	for _, tc := range []struct {
		env, val, key string
	}{
		{"ZOO_DEAD_LETTER", "on", "dead_letter.max_failures"},
		{"ZOO_INTAKE_MERGE", "on", "intake.merge"},
		{"ZOO_INTAKE_STORM", "on", "intake.storm"},
		{"ZOO_INTAKE_STORM", "low", "intake.storm"},
		{"ZOO_RESTART_REPEAT", "on", "restart_limit.repeat"},
		{"ZOO_RESTART_INTENSITY", "on", "restart_limit.intensity"},
		{"ZOO_RESTART_STORM", "on", "restart_limit.storm"},
		{"ZOO_PARTIAL_REVERT", "on", "propose.partial_revert"},
		{"ZOO_REVERT_REVIEW", "on", "verify.revert_review"},
		{"ZOO_OBS_GAP", "on", "observability_gap"},
		{"ZOO_OP_PRECISION", "on", "gate.op_precision"},
		{"ZOO_HORIZONTAL_SCAN", "on", "horizontal_scan"},
		{"ZOO_OP_PRECISION", "off", "gate.op_precision"},
		{"ZOO_HORIZONTAL_SCAN", "off", "horizontal_scan"},
		{"ZOO_NOAI_FIXES", "diffdx", "differential"},
		{"ZOO_NOAI_FIXES", "deploc", "dep_localization"},
		{"ZOO_ARBITRATION", "conservative", "pipeline.arbitration"},
	} {
		got, err := apply(cfg, env(map[string]string{tc.env: tc.val}))
		if err != nil {
			t.Fatalf("%s=%s: %v", tc.env, tc.val, err)
		}
		c := loadRendered(t, dir, got)
		if want := tc.val != "off"; switchOn(t, c, tc.key) != want {
			t.Errorf("%s=%s: %s on = %v\n%s", tc.env, tc.val, tc.key, !want, got)
		}
		for _, s := range server.Switches {
			if s.Status == server.SwitchUnverified && s.Key != tc.key && s.Key != also[tc.env] && s.On(c) != baseOn[s.Key] {
				t.Errorf("%s=%s also changed %s", tc.env, tc.val, s.Key)
			}
		}
		if (tc.val == "on") && baseOn[tc.key] && got != cfg {
			t.Errorf("%s=on on a template that has it changed the config", tc.env)
		}
	}
	// the values: the documented defaults
	c := loadRendered(t, dir, must2(switchKnobsOn(cfg, env(map[string]string{"ZOO_RESTART_REPEAT": "on", "ZOO_RESTART_INTENSITY": "on", "ZOO_RESTART_STORM": "on", "ZOO_OBS_GAP": "on"}))))
	if b := c.RestartLimit.Storm; b == nil || b.Limit != 3 || time.Duration(b.Window) != 30*time.Minute {
		t.Errorf("storm %+v", b)
	}
	if r := c.RestartLimit.Repeat; r.Limit != 2 || time.Duration(r.Window) != 30*time.Minute {
		t.Errorf("repeat %+v", r)
	}
	if i := c.RestartLimit.Intensity; i.Limit != 3 || time.Duration(i.Backoff) != 10*time.Minute {
		t.Errorf("intensity %+v", i)
	}
	if g := c.ObsGap; g.Source != "prometheus" || g.Definitions.Dir != "obsgap-defs" || g.OpenPRs {
		t.Errorf("obsgap %+v", g)
	}
	both := loadRendered(t, dir, must2(switchKnobsOn(cfg, env(map[string]string{"ZOO_INTAKE_MERGE": "on", "ZOO_INTAKE_STORM": "on"}))))
	if m, s := both.Intake.Merge, both.Intake.Storm; m == nil || time.Duration(m.ReflapWindow) != 15*time.Minute || s == nil ||
		s.Threshold != 20 || time.Duration(s.Window) != 2*time.Minute || time.Duration(s.Collect) != 30*time.Second || s.MaxPerRound != 10 || both.Intake.Alerts == nil {
		t.Errorf("intake merge %+v storm %+v alerts %v", m, s, both.Intake.Alerts != nil)
	}
	if s := loadRendered(t, dir, must2(switchKnobsOn(cfg, env(map[string]string{"ZOO_INTAKE_STORM": "low"})))).Intake.Storm; s == nil || s.Threshold != 3 || s.MaxPerRound != 2 {
		t.Errorf("intake storm low %+v", s)
	}
	if d := loadRendered(t, dir, must2(switchKnobsOn(cfg, env(map[string]string{"ZOO_DEAD_LETTER": "on"})))).DeadLetter; d == nil || d.MaxFailures != 5 || d.Window != 0 || d.File != "" {
		t.Errorf("dead_letter %+v", d)
	}
	if rr := loadRendered(t, dir, must2(switchKnobsOn(cfg, env(map[string]string{"ZOO_REVERT_REVIEW": "on"})))).Verify.RevertReview; rr == nil || time.Duration(rr.Settle) != 3*time.Minute {
		t.Errorf("revert_review %+v", rr)
	}
}

// off removes only the switch: the gate block keeps lab_bypass, the comments stay, the rest is byte for byte; both zoo
// templates.
func TestSwitchKnobsOffRemovesOnlyTheSwitch(t *testing.T) {
	for _, tpl := range []string{"remedy.zoo.yaml", "remedy.zoo.escalate.yaml"} {
		b, err := os.ReadFile(filepath.Join("..", tpl))
		if err != nil {
			t.Fatal(err)
		}
		cfg := string(b)
		got, err := switchKnobsOn(cfg, env(map[string]string{"ZOO_OP_PRECISION": "off", "ZOO_HORIZONTAL_SCAN": "off"}))
		if err != nil {
			t.Fatal(err)
		}
		var removed []string
		gl := strings.Split(got, "\n")
		i := 0
		for _, l := range strings.Split(cfg, "\n") {
			if i < len(gl) && gl[i] == l {
				i++
				continue
			}
			removed = append(removed, strings.TrimSpace(l))
		}
		if i != len(gl) || len(removed) != 2 || !strings.HasPrefix(removed[0], "op_precision:") ||
			!strings.HasPrefix(removed[1], "horizontal_scan:") {
			t.Errorf("%s: removed %q", tpl, removed)
		}
		if !strings.Contains(got, "gate:\n  lab_bypass: true\n") {
			t.Errorf("%s: gate block lost", tpl)
		}
	}
}

// Errors: unknown values, a second section, no prometheus source; on a config without the switches, on adds them.
func TestSwitchKnobsErrors(t *testing.T) {
	dir := t.TempDir()
	cfg := zooTemplate(t, dir)
	for name, m := range map[string]map[string]string{
		"value":       {"ZOO_RESTART_REPEAT": "yes"},
		"value 2":     {"ZOO_HORIZONTAL_SCAN": "true"},
		"value 3":     {"ZOO_OBS_GAP": "1"},
		"twice obs":   {"ZOO_OBS_GAP": "on"},
		"twice limit": {"ZOO_RESTART_REPEAT": "on"},
	} {
		in := cfg
		if strings.HasPrefix(name, "twice") {
			in += "observability_gap: {source: prometheus, definitions: {dir: x}}\nrestart_limit: {repeat: {limit: 1, window: 1h}}\n"
		}
		if _, err := switchKnobsOn(in, env(m)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	noProm := strings.Replace(cfg, "  prometheus: {type", "  other: {type", 1)
	if _, err := switchKnobsOn(noProm, env(map[string]string{"ZOO_OBS_GAP": "on"})); err == nil {
		t.Error("obs gap without a prometheus source accepted")
	}
	bare := removeKey(removeKey(cfg, "horizontal_scan", ""), "gate", "op_precision")
	got, err := switchKnobsOn(bare, env(map[string]string{"ZOO_OP_PRECISION": "on", "ZOO_HORIZONTAL_SCAN": "on", "ZOO_RESTART_REPEAT": "on", "ZOO_RESTART_INTENSITY": "on"}))
	if err != nil {
		t.Fatal(err)
	}
	c := loadRendered(t, dir, got)
	for _, k := range []string{"gate.op_precision", "horizontal_scan", "restart_limit.repeat", "restart_limit.intensity"} {
		if !switchOn(t, c, k) {
			t.Errorf("%s not on\n%s", k, got[len(bare)-40:])
		}
	}
	if sum := gen1EnvSummary(env(map[string]string{"ZOO_OBS_GAP": "on", "ZOO_OP_PRECISION": "off"})); sum != "ZOO_OBS_GAP=on ZOO_OP_PRECISION=off" {
		t.Errorf("summary %q", sum)
	}
}
