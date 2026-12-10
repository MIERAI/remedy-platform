package server

import (
	"testing"

	"gopkg.in/yaml.v3"
)

// propose.partial_revert is off unless set.
func TestProposePartialRevertConfig(t *testing.T) {
	var c Config
	if err := yaml.Unmarshal([]byte("propose: {issues: true}\n"), &c); err != nil || c.Propose.PartialRevert {
		t.Fatalf("default: %v %v", c.Propose, err)
	}
	if err := yaml.Unmarshal([]byte("propose: {partial_revert: true}\n"), &c); err != nil || !c.Propose.PartialRevert {
		t.Fatalf("on: %v %v", c.Propose, err)
	}
}
