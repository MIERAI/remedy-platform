package main

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// evidenceOff (ZOO_EVIDENCE=off): the rendered remedy.yaml without the evidence contexts of the 2026-12 series, for
// comparing a run with them and one without on the same build and the same scenarios. db_state and activity are
// dropped; kube_state keeps everything it had before, minus the blocked-pod evidence and the undeclared-object
// findings (kube_state.without). The text of the file is otherwise as rendered.
func evidenceOff(rendered string) (string, error) {
	var m map[string]any
	if err := yaml.Unmarshal([]byte(rendered), &m); err != nil {
		return "", err
	}
	delete(m, "db_state")
	delete(m, "activity")
	if ks, ok := m["kube_state"].(map[string]any); ok {
		ks["without"] = []any{"blocked", "strays"}
	} else {
		return "", fmt.Errorf("ZOO_EVIDENCE=off: the config has no kube_state section")
	}
	b, err := yaml.Marshal(m)
	return string(b), err
}
