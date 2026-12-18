package main

// The switches of the 2026-12-16 repairs (R1–R3; each default off, unverified), one knob each. Unset / off = the
// config as rendered, byte for byte.
//
//	ZOO_REVERT_UPSTREAM=on        action_policy.revert_upstream: true (revert an upstream workload's commit, R1)
//	ZOO_REVERT_NETWORK_FIELDS=on  action_policy.revert_network_fields: true (revert a commit that changed only the
//	                              workload's own network fields, R2)
//	ZOO_REGRESSION_LAG=on         verify.regression_lag_aware: true (the regression watch waits out the original
//	                              fault's lag, R3)
//	ZOO_REVERT_CAUSE=on           verify.revert_cause: true (a resolved revert-change records a cause check when the
//	                              culprit commit's change is gone from the live workload; closed loop round 0)
//	ZOO_REVERT_RECENT_COMMIT=on   action_policy.revert_recent_commit: true (model-free stage recent_commit: revert the
//	                              alerting workload's most recent commit when its fields fit the symptom)
//	ZOO_REVIVED_RS=on             recent_change.revived_replicasets: true (a ReplicaSet scaled up again is a rollout)

import (
	"fmt"
	"regexp"
	"strings"
)

// repairKnobs: env → section, key; applied in this order after ZOO_REVERT_ONLY_CAUSE.
var repairKnobs = []struct{ env, section, key string }{
	{"ZOO_REVERT_UPSTREAM", "action_policy", "revert_upstream"},
	{"ZOO_REVERT_NETWORK_FIELDS", "action_policy", "revert_network_fields"},
	{"ZOO_REGRESSION_LAG", "verify", "regression_lag_aware"},
	{"ZOO_REVERT_CAUSE", "verify", "revert_cause"},
	{"ZOO_REVERT_RECENT_COMMIT", "action_policy", "revert_recent_commit"},
	{"ZOO_REVIVED_RS", "recent_change", "revived_replicasets"},
}

// repairKnobsOn applies every knob of repairKnobs.
func repairKnobsOn(rendered string, getenv func(string) string) (string, error) {
	var err error
	for _, k := range repairKnobs {
		if rendered, err = sectionKeyOn(rendered, getenv, k.env, k.section, k.key); err != nil {
			return "", err
		}
	}
	return rendered, nil
}

// sectionKeyOn: env=on puts `key: true` into the config's top-level section (a block or a one-line {...} section,
// e.g. the action_policy ZOO_ACTION_ALLOW writes), or adds a one-line section. "" / off = as rendered; a section that
// already sets the key is an error (the job would not run with what it asked for).
func sectionKeyOn(rendered string, getenv func(string) string, env, section, key string) (string, error) {
	return sectionValueOn(rendered, getenv, env, section, key, "true")
}

// sectionValueOn: sectionKeyOn with `key: value` (value one line, e.g. a {...} map).
func sectionValueOn(rendered string, getenv func(string) string, env, section, key, value string) (string, error) {
	switch v := strings.TrimSpace(getenv(env)); v {
	case "", "off":
		return rendered, nil
	case "on":
	default:
		return "", fmt.Errorf("%s=%q: want on or off", env, v)
	}
	head := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(section) + `:(.*)$`)
	m := head.FindStringSubmatch(rendered)
	if m == nil {
		return appendTop(rendered, section+": {"+key+": "+value+"}"), nil
	}
	if strings.Contains(m[1], key) ||
		regexp.MustCompile(`(?m)^  `+key+`:`).MatchString(sectionBody(rendered, section)) {
		return "", fmt.Errorf("%s: %s already sets %s", env, section, key)
	}
	switch rest := strings.TrimSpace(stripComment(m[1])); {
	case rest == "":
		return strings.Replace(rendered, m[0], m[0]+"\n  "+key+": "+value, 1), nil
	case strings.HasPrefix(rest, "{") && strings.HasSuffix(rest, "}"):
		return strings.Replace(rendered, m[0], section+": {"+key+": "+value+", "+strings.TrimPrefix(rest, "{"), 1), nil
	}
	return "", fmt.Errorf("%s: the config's %s: section is neither a block nor a one-line {...} section", env, section)
}
