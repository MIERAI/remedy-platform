package main

// Knobs for the unverified switches of `remedy switches` that no other knob covers (2026-12-16), so each can be
// measured on against off in the zoo. Unset = the config as rendered, byte for byte. Each "on" writes the switch's
// minimal valid section (the defaults its config documents):
//
//	ZOO_RESTART_REPEAT=on     restart_limit.repeat: {limit: 2, window: 30m}
//	ZOO_RESTART_INTENSITY=on  restart_limit.intensity: {limit: 3, window: 30m, backoff: 10m}
//	ZOO_RESTART_STORM=on      restart_limit.storm: {limit: 3, window: 30m} — PRs of the lane's namespace, any action on any
//	                          object (A3, 2026-12-17)
//	ZOO_PARTIAL_REVERT=on     propose.partial_revert: true
//	ZOO_DEAD_LETTER=on        dead_letter: {max_failures: 5} — an incident whose steps failed 5 times within 2h is
//	                          parked report-only (A5 step 3); the block also turns the intake part (switch
//	                          dead_letter: unparseable pushes to <state>/dead-letters.jsonl, unmapped counts) on
//	ZOO_INTAKE_MERGE=on       intake.merge: {reflap_window: 15m} — a re-fire within 15m of its previous incident's end
//	                          borrows that incident's diagnosis when it had no fix (A5 step 4)
//	ZOO_INTAKE_STORM=on       intake.storm: {threshold: 20, window: 2m, collect: 30s, max_per_round: 10} — batching under
//	                          an alert storm, repeated webhook deliveries merged in the inbox (A5 step 5)
//	ZOO_INTAKE_STORM=low      intake.storm: {threshold: 3, window: 2m, collect: 30s, max_per_round: 2} — the same with a
//	                          threshold a single zoo scenario reaches (one scenario opens 1–5 incidents), so the storm
//	                          path runs on real alerts
//	ZOO_REVERT_REVIEW=on      verify.revert_review: {settle: 3m} — the regression watch's reverts are reviewed 6m after
//	                          the revert went live (zoo-scaled; the run waits for a pending review)
//	ZOO_OBS_GAP=on            observability_gap: {source: prometheus, definitions: {dir: obsgap-defs}} — the zoo has
//	                          no SLO definition repository: the directory (next to the rendered config) is empty, so
//	                          the check reads the selector from the alerting rule's absent() expression and is report
//	                          only (no open_prs)
//
// The zoo templates (remedy.zoo.yaml, remedy.zoo.escalate.yaml) already turn two switches on, so for them the
// measurable arm is off:
//
//	ZOO_OP_PRECISION=off|on     gate.op_precision (off: the key removed from gate; on: as rendered, or
//	                            {window: 20, min_samples: 5, threshold: 0.5})
//	ZOO_HORIZONTAL_SCAN=off|on  horizontal_scan (off: the section removed; on: as rendered, or
//	                            {source: prometheus, scope: namespace})
//
// Another value, or a config the section cannot be put into (or already sets the key an on writes), is an error.

import (
	"fmt"
	"regexp"
	"strings"
)

// switchKnobs: env → section, key, value; applied in this order after repairKnobs.
var switchKnobs = []struct{ env, section, key, value string }{
	{"ZOO_RESTART_REPEAT", "restart_limit", "repeat", "{limit: 2, window: 30m}"},
	{"ZOO_RESTART_INTENSITY", "restart_limit", "intensity", "{limit: 3, window: 30m, backoff: 10m}"},
	{"ZOO_RESTART_STORM", "restart_limit", "storm", "{limit: 3, window: 30m}"},
	{"ZOO_PARTIAL_REVERT", "propose", "partial_revert", "true"},
	{"ZOO_DEAD_LETTER", "dead_letter", "max_failures", "5"},
	{"ZOO_INTAKE_MERGE", "intake", "merge", "{reflap_window: 15m}"},
	{"ZOO_INTAKE_STORM", "intake", "storm", "{threshold: 20, window: 2m, collect: 30s, max_per_round: 10}"},
	{"ZOO_REVERT_REVIEW", "verify", "revert_review", "{settle: 3m}"},
}

// stormLow: ZOO_INTAKE_STORM=low.
const stormLow = "{threshold: 3, window: 2m, collect: 30s, max_per_round: 2}"

// presentKnobs: switches the zoo templates already turn on. key "" = the whole top-level section is the switch.
var presentKnobs = []struct{ env, section, key, value string }{
	{"ZOO_OP_PRECISION", "gate", "op_precision", "{window: 20, min_samples: 5, threshold: 0.5}"},
	{"ZOO_HORIZONTAL_SCAN", "horizontal_scan", "", "{source: prometheus, scope: namespace}"},
}

// switchKnobEnvs: every env of this file, for the run's log.
func switchKnobEnvs() []string {
	out := []string{}
	for _, k := range switchKnobs {
		out = append(out, k.env)
	}
	out = append(out, "ZOO_OBS_GAP")
	for _, k := range presentKnobs {
		out = append(out, k.env)
	}
	return out
}

var promSourceRe = regexp.MustCompile(`(?m)^sources:\s*\n(?:[ \t#].*\n|\n)*?  prometheus:`)

// switchKnobsOn applies every knob of this file.
func switchKnobsOn(rendered string, getenv func(string) string) (string, error) {
	var err error
	for _, k := range switchKnobs {
		get, value := getenv, k.value
		if k.env == "ZOO_INTAKE_STORM" && strings.TrimSpace(getenv(k.env)) == "low" {
			get, value = func(string) string { return "on" }, stormLow
		}
		if rendered, err = sectionValueOn(rendered, get, k.env, k.section, k.key, value); err != nil {
			return "", err
		}
	}
	if rendered, err = obsGapOn(rendered, getenv); err != nil {
		return "", err
	}
	for _, k := range presentKnobs {
		if rendered, err = presentKnob(rendered, getenv, k.env, k.section, k.key, k.value); err != nil {
			return "", err
		}
	}
	return rendered, nil
}

func onOff(getenv func(string) string, env string) (string, error) {
	switch v := strings.TrimSpace(getenv(env)); v {
	case "", "on", "off":
		return v, nil
	default:
		return "", fmt.Errorf("%s=%q: want on or off", env, v)
	}
}

// obsGapOn: ZOO_OBS_GAP=on adds the observability_gap section (report only, no definitions).
func obsGapOn(rendered string, getenv func(string) string) (string, error) {
	v, err := onOff(getenv, "ZOO_OBS_GAP")
	if err != nil || v != "on" {
		return rendered, err
	}
	if regexp.MustCompile(`(?m)^observability_gap:`).MatchString(rendered) {
		return "", fmt.Errorf("ZOO_OBS_GAP: the config already has an observability_gap: section")
	}
	if !promSourceRe.MatchString(rendered) {
		return "", fmt.Errorf("ZOO_OBS_GAP: the config has no source named prometheus")
	}
	return appendTop(rendered, "observability_gap: {source: prometheus, definitions: {dir: obsgap-defs}}"), nil
}

// presentKnob: on = as rendered when the switch is there, else its minimal section; off = the switch removed.
func presentKnob(rendered string, getenv func(string) string, env, section, key, value string) (string, error) {
	v, err := onOff(getenv, env)
	if err != nil || v == "" {
		return rendered, err
	}
	has := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(section) + `:`).MatchString(rendered)
	if key != "" {
		has = has && regexp.MustCompile(`(?m)^  `+regexp.QuoteMeta(key)+`:`).MatchString(sectionBody(rendered, section))
		if m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(section) + `:(.*)$`).FindStringSubmatch(rendered); m != nil &&
			strings.TrimSpace(stripComment(m[1])) != "" {
			return "", fmt.Errorf("%s: the config's %s: section is not a block section", env, section)
		}
	}
	switch {
	case v == "on" && has:
		return rendered, nil
	case v == "on" && !promSourceRe.MatchString(rendered):
		return "", fmt.Errorf("%s: the config has no source named prometheus", env)
	case v == "on" && key == "":
		return appendTop(rendered, section+": "+value), nil
	case v == "on":
		return sectionValueOn(rendered, func(string) string { return "on" }, env, section, key, value)
	case !has:
		return rendered, nil // off and not there: nothing to remove
	}
	return removeKey(rendered, section, key), nil
}

// removeKey: the top-level section (key "") or its two-space-indented key removed, with the lines indented deeper
// below it (a block value). Comment lines stay.
func removeKey(s, section, key string) string {
	lines := strings.SplitAfter(s, "\n")
	var out []string
	in, drop := false, -1 // drop: the indent below which lines belong to the removed entry
	for _, l := range lines {
		body := strings.TrimRight(l, "\n")
		indent := len(body) - len(strings.TrimLeft(body, " "))
		if drop >= 0 {
			if strings.TrimSpace(body) != "" && indent > drop && !strings.HasPrefix(strings.TrimSpace(body), "#") {
				continue
			}
			drop = -1
		}
		if body != "" && indent == 0 && !strings.HasPrefix(body, "#") {
			in = strings.HasPrefix(body, section+":")
			if in && key == "" {
				drop = 0
				continue
			}
		}
		if in && key != "" && indent == 2 && strings.HasPrefix(strings.TrimSpace(body), key+":") {
			drop = 2
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "")
}
