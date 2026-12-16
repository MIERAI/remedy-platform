package main

// ZOO_DOMAIN (2026-12-14): domain diagnosis in the rendered remedy.yaml (server `domain:` section, design §6.32).
// Domain diagnosis is ON by default on the platform (any config with an ai section), so:
//
//	unset            the config as rendered, byte for byte: the platform's default (network, the look-alike
//	                 checklists, and node with vocab v0.3 / v0.4; triage on)
//	ZOO_DOMAIN=off   domain: {enabled: false} — the AI diagnosis as it was before domain diagnosis
//	ZOO_DOMAIN=on    explicit: triage + network, the look-alike checklists and node (needs ZOO_VOCAB=v0.3 or v0.4)
//	ZOO_DOMAIN=all   the same experts on every incident, no triage (the comparison arm; needs ZOO_VOCAB=v0.3 or v0.4)
//
// on / all name the node expert, which names faults with the place node_component, so the config must use vocab v0.3 or v0.4.
// The checklist is the repository's eval/discriminate/k8s-lookalike.yaml. The code expert is left out: the live
// platform has no code source. Another value, or a config that already has a domain: section, is an error.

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
	case "":
		return rendered, nil
	case "off":
		if regexp.MustCompile(`(?m)^domain:`).MatchString(rendered) {
			return "", fmt.Errorf("ZOO_DOMAIN: the config already has a domain: section")
		}
		return appendTop(rendered, "domain: {enabled: false}"), nil
	case "on":
	case "all":
		triage = "false"
	default:
		return "", fmt.Errorf("ZOO_DOMAIN=%q: want on, all or off", v)
	}
	if !regexp.MustCompile(`(?m)^vocab: v0\.[34]\s*$`).MatchString(rendered) {
		return "", fmt.Errorf("ZOO_DOMAIN: the node expert needs vocab v0.3 or v0.4 (set ZOO_VOCAB=v0.3 or v0.4)")
	}
	if regexp.MustCompile(`(?m)^domain:`).MatchString(rendered) {
		return "", fmt.Errorf("ZOO_DOMAIN: the config already has a domain: section")
	}
	chk := filepath.Join(repo, "eval", "discriminate", "k8s-lookalike.yaml")
	return appendTop(rendered, fmt.Sprintf("domain: {triage: %s, experts: [network, lookalike, node], checklist: %q}", triage, chk)), nil
}
