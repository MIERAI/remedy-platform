package main

// ZOO_TRACE (2026-12-15): the platform's offline incident trace (server `trace:` section, internal/trace, design
// §6.27) in the rendered remedy.yaml, written into the scenario's result dir (<scenario>/traces) so it is archived
// with the results and `remedy replay --trace` can be run on it later.
//
//	unset / off     the config as rendered, byte for byte (trace off: the platform's default)
//	ZOO_TRACE=on    trace: {enabled: true, dir: <scenario>/traces}
//
// Another value, or a config that already has a trace: section, is an error.

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

func traceOn(rendered string, getenv func(string) string, scenarioDir string) (string, error) {
	switch v := strings.TrimSpace(getenv("ZOO_TRACE")); v {
	case "", "off":
		return rendered, nil
	case "on":
	default:
		return "", fmt.Errorf("ZOO_TRACE=%q: want on or off", v)
	}
	if regexp.MustCompile(`(?m)^trace:`).MatchString(rendered) {
		return "", fmt.Errorf("ZOO_TRACE: the config already has a trace: section")
	}
	return appendTop(rendered, fmt.Sprintf("trace: {enabled: true, dir: %q}", filepath.Join(scenarioDir, "traces"))), nil
}
