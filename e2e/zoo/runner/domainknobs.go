package main

// ZOO_DOMAIN (2026-12-14): domain diagnosis in the rendered remedy.yaml (server `domain:` section, design §6.32).
//
//	ZOO_DOMAIN=on    triage + the experts of the triaged domains: node and the look-alike checklists
//	ZOO_DOMAIN=all   every expert on every incident, no triage (the comparison arm)
//
// The node expert names faults with the place node_component, so the config must use vocab v0.3 (ZOO_VOCAB=v0.3). The
// checklist is the repository's eval/discriminate/k8s-lookalike.yaml. The code expert is left out: the live platform
// has no code source. Unset / off = the config as rendered, byte for byte; another value, a config without vocab v0.3
// or one that already has a domain: section is an error.

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

func domainOn(rendered string, getenv func(string) string, repo string) (string, error) {
	v := strings.TrimSpace(getenv("ZOO_DOMAIN"))
	triage := "true"
	switch v {
	case "", "off":
		return rendered, nil
	case "on":
	case "all":
		triage = "false"
	default:
		return "", fmt.Errorf("ZOO_DOMAIN=%q: want on, all or off", v)
	}
	if !regexp.MustCompile(`(?m)^vocab: v0\.3\s*$`).MatchString(rendered) {
		return "", fmt.Errorf("ZOO_DOMAIN: the node expert needs vocab v0.3 (set ZOO_VOCAB=v0.3)")
	}
	if regexp.MustCompile(`(?m)^domain:`).MatchString(rendered) {
		return "", fmt.Errorf("ZOO_DOMAIN: the config already has a domain: section")
	}
	chk := filepath.Join(repo, "eval", "discriminate", "k8s-lookalike.yaml")
	return appendTop(rendered, fmt.Sprintf("domain: {triage: %s, experts: [node, lookalike], checklist: %q}", triage, chk)), nil
}
