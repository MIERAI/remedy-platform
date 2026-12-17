package main

// Full power in the synthetic lab (design §6.40, 2026-12-17): two arms, one at a time. Unset / off = the config as
// rendered, byte for byte.
//
//	ZOO_LIVE_ACTIONS=on  live_actions: the model names one live op (restart, exec, k8s-delete, k8s-patch) after a
//	                     diagnosis without a platform change; applied directly with the zoo's kubeconfig, verified by
//	                     the triggering alert (hold 2m / within 12m) plus workload health; the source exec on
//	ZOO_FREE_REPAIR=on   free_repair: a sandboxed shell session (20 commands, 10 minutes) in the lane's namespace with
//	                     a clone of the zoo's gitops repository; the other lanes' namespaces (storefront-*) are the
//	                     contamination boundary; a contaminated scenario is invalid (contamination marker in state/)
//
// Both need an allow-list that allows their ops (ZOO_ACTION_ALLOW with "*", the v3 file) to act where the default
// allow-list stops them; the config check refuses both at once.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const fullPowerVerify = "{source: prometheus, within: 12m, hold: 2m}"

func knobOn(getenv func(string) string, env string) (bool, error) {
	switch v := strings.TrimSpace(getenv(env)); v {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	default:
		return false, fmt.Errorf("%s=%q: want on or off", env, v)
	}
}

// fullPowerOn: the sections of ZOO_LIVE_ACTIONS / ZOO_FREE_REPAIR for the lane namespace ns of work dir work.
func fullPowerOn(rendered string, getenv func(string) string, work, ns string) (string, error) {
	la, err := knobOn(getenv, "ZOO_LIVE_ACTIONS")
	if err != nil {
		return "", err
	}
	fr, err := knobOn(getenv, "ZOO_FREE_REPAIR")
	if err != nil {
		return "", err
	}
	if la && fr {
		return "", fmt.Errorf("ZOO_LIVE_ACTIONS and ZOO_FREE_REPAIR: one arm at a time")
	}
	kc := filepath.Join(work, "kubeconfig")
	switch {
	case la:
		if regexp.MustCompile(`(?m)^live_actions:`).MatchString(rendered) {
			return "", fmt.Errorf("ZOO_LIVE_ACTIONS: the config already has a live_actions: section")
		}
		return appendTop(rendered, fmt.Sprintf("live_actions: {kubeconfig: %q, namespace: %q, exec_evidence: true, verify: %s}", kc, ns, fullPowerVerify)), nil
	case fr:
		if regexp.MustCompile(`(?m)^free_repair:`).MatchString(rendered) {
			return "", fmt.Errorf("ZOO_FREE_REPAIR: the config already has a free_repair: section")
		}
		return appendTop(rendered, fmt.Sprintf("free_repair: {kubeconfig: %q, namespace: %q, foreign_namespaces: '^storefront-.+$', repo: %q, "+
			"exec_evidence: true, steps: 20, budget: 10m, command_timeout: 60s, verify: %s}", kc, ns, filepath.Join(work, "gitops"), fullPowerVerify)), nil
	}
	return rendered, nil
}

// contamination: the reasons a free repair session in the scenario's state directory reached outside its lane ("" =
// none; the marker file free_repair writes).
func contamination(state string) string {
	b, err := os.ReadFile(filepath.Join(state, "contaminated"))
	if err != nil {
		return ""
	}
	var reasons []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if _, why, ok := strings.Cut(l, "\t"); ok {
			reasons = append(reasons, why)
		}
	}
	return strings.Join(reasons, " | ")
}
