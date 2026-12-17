package server

import "testing"

// verify.discriminating and gate.exclude_rollout_cures: off unless set; verify.cure: on unless written false
// (2026-12-17, defaults.go).
func TestResolvedSwitchesConfig(t *testing.T) {
	c, err := loadYAML(t, labBase)
	if err != nil {
		t.Fatal(err)
	}
	if c.Verify.Discriminating || !c.Verify.Cure || c.Gate.ExcludeRolloutCures {
		t.Fatalf("default: %+v %+v", c.Verify, c.Gate)
	}
	c, err = loadYAML(t, labBase+"verify: {discriminating: true, cure: true}\ngate: {exclude_rollout_cures: true}\n")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Verify.Discriminating || !c.Verify.Cure || !c.Gate.ExcludeRolloutCures {
		t.Fatalf("on: %+v %+v", c.Verify, c.Gate)
	}
	c, err = loadYAML(t, labBase+"verify: {cure: false}\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.Verify.Cure {
		t.Fatalf("cure: false: %+v", c.Verify)
	}
}
