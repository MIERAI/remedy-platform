package main

// ZOO_ARBITRATION (2026-12-15): the platform's arbitration of the diagnosis stages' conclusions (server
// `pipeline.arbitration`, internal/pipeline, design §6.33) in the rendered remedy.yaml.
//
//	unset               the config as rendered, byte for byte (the platform's default: the first conclusion wins)
//	first|conservative  pipeline: {arbitration: <value>}
//
// Another value, or a config that already has a pipeline: section, is an error.

import (
	"fmt"
	"regexp"
	"strings"
)

func arbitrationOn(rendered string, getenv func(string) string) (string, error) {
	v := strings.TrimSpace(getenv("ZOO_ARBITRATION"))
	switch v {
	case "":
		return rendered, nil
	case "first", "conservative":
	default:
		return "", fmt.Errorf("ZOO_ARBITRATION=%q: want first or conservative", v)
	}
	if regexp.MustCompile(`(?m)^pipeline:`).MatchString(rendered) {
		return "", fmt.Errorf("ZOO_ARBITRATION: the config already has a pipeline: section")
	}
	return appendTop(rendered, "pipeline: {arbitration: "+v+"}"), nil
}
