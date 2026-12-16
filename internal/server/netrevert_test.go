package server

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
)

// action_policy.revert_network_fields: off by default (the effective policy and its digest as before), on under either
// key, refused in two places; it reaches the decision switches (FixesOf) and is an unverified switch.
func TestRevertNetworkFieldsConfig(t *testing.T) {
	c, err := loadYAML(t, labBase)
	if err != nil {
		t.Fatal(err)
	}
	if c.FixesOf().RevertNetworkFields || c.FixesOf() != (axisrules.Fixes{Origin: true, StrayOverDrift: true, DriftMemory: true}) {
		t.Fatalf("off: %+v", c.FixesOf())
	}
	text, digest, err := c.EffectivePolicy()
	if err != nil || strings.Contains(text, "revert_network_fields") {
		t.Fatalf("off: the effective policy names the switch:\n%s", text)
	}
	cf, _ := loadYAML(t, labBase+"action_policy: {revert_network_fields: false}\n")
	if _, d, _ := cf.EffectivePolicy(); d != digest {
		t.Error("off written out: digest changed")
	}
	co, err := loadYAML(t, labBase+"action_policy: {revert_network_fields: true}\n")
	if err != nil || !co.FixesOf().RevertNetworkFields {
		t.Fatalf("action_policy: %v %+v", err, co.FixesOf())
	}
	cn, err := loadYAML(t, labBase+"safety_policy: {version: remedy.policy/v1, revert_network_fields: true}\n")
	if err != nil || cn.FixesOf() != co.FixesOf() {
		t.Fatalf("safety_policy: %v", err)
	}
	po, do, _ := co.EffectivePolicy()
	pn, dn, _ := cn.EffectivePolicy()
	if po != pn || do != dn || do == digest || !strings.Contains(po, "revert_network_fields: true") {
		t.Errorf("on: effective policy\n%s\n---\n%s", po, pn)
	}
	if _, err := loadYAML(t, labBase+"safety_policy: {version: remedy.policy/v1, revert_network_fields: false}\naction_policy: {revert_network_fields: true}\n"); err == nil || !strings.Contains(err.Error(), "set it in one place") {
		t.Errorf("two places: %v", err)
	}
	var on []string
	for _, s := range co.unverifiedOn() {
		on = append(on, s.Key)
	}
	if len(on) != 1 || on[0] != "action_policy.revert_network_fields" {
		t.Errorf("unverified on: %v", on)
	}
}
