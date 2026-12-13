package server

import "testing"

// verify.discriminating, verify.cure and gate.exclude_rollout_cures: off unless set.
func TestResolvedSwitchesConfig(t *testing.T) {
	c, err := loadYAML(t, labBase)
	if err != nil {
		t.Fatal(err)
	}
	if c.Verify.Discriminating || c.Verify.Cure || c.Gate.ExcludeRolloutCures {
		t.Fatalf("default: %+v %+v", c.Verify, c.Gate)
	}
	c, err = loadYAML(t, labBase+"verify: {discriminating: true, cure: true}\ngate: {exclude_rollout_cures: true}\n")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Verify.Discriminating || !c.Verify.Cure || !c.Gate.ExcludeRolloutCures {
		t.Fatalf("on: %+v %+v", c.Verify, c.Gate)
	}
}
