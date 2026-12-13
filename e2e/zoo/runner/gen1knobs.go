package main

// Switches for the next examination's conditions, each one section of the rendered remedy.yaml (2026-12-13):
//
//	ZOO_VOCAB=v0.2           vocab: v0.2 — the where vocabulary of the taxonomy contract v0.2 (the place admission, the
//	                         conclusion field culprit_object, constraint objects never stray_object, one drift table)
//	ZOO_GEN1_FIXES=on        every platform switch of #155 / #156: workload_spec + recent_change.config_refs,
//	                         recent_change.facts_only, verify.discriminating, verify.cure, gate.exclude_rollout_cures
//	ZOO_ACTION_ALLOW=<file>  action_policy.allow from that YAML file (the allow section itself: min_confidence,
//	                         needs_human, rules, default, mitigations); the file lives on the machine that runs the zoo
//
// Unset (or off) = the config as rendered, byte for byte. A value the switch does not know, a config the section
// cannot be put into, or an allow file that is not a valid allow-list is an error: a comparison that silently ran
// without its condition would compare nothing.

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/server"
)

// vocabOn: ZOO_VOCAB=v0.2 adds `vocab: v0.2`. "" / off = the config as rendered.
func vocabOn(rendered string, getenv func(string) string) (string, error) {
	v := strings.TrimSpace(getenv("ZOO_VOCAB"))
	switch v {
	case "", "off":
		return rendered, nil
	case string(decide.VocabV02):
	default:
		return "", fmt.Errorf("ZOO_VOCAB=%q: want v0.2 or off", v)
	}
	if regexp.MustCompile(`(?m)^vocab:`).MatchString(rendered) {
		return "", fmt.Errorf("ZOO_VOCAB: the config already has a vocab: line")
	}
	return appendTop(rendered, "vocab: "+v), nil
}

// gen1FixesOn: ZOO_GEN1_FIXES=on turns on the switches of #155 / #156 in the rendered config. "" / off = as rendered.
func gen1FixesOn(rendered string, getenv func(string) string) (string, error) {
	switch v := strings.TrimSpace(getenv("ZOO_GEN1_FIXES")); v {
	case "", "off":
		return rendered, nil
	case "on":
	default:
		return "", fmt.Errorf("ZOO_GEN1_FIXES=%q: want on or off", v)
	}
	s := rendered
	// workload_spec: true (config_refs takes the references from the rendered workload)
	ws := regexp.MustCompile(`(?m)^workload_spec:.*$`)
	switch m := ws.FindString(s); {
	case m == "":
		s = appendTop(s, "workload_spec: true")
	case !regexp.MustCompile(`^workload_spec:\s*true\b`).MatchString(m):
		s = ws.ReplaceAllString(s, "workload_spec: true")
	}
	// recent_change: a one-line section; config_refs and facts_only go into it
	rc := regexp.MustCompile(`(?m)^recent_change: \{(.*)\}(.*)$`)
	m := rc.FindStringSubmatch(s)
	if m == nil {
		return "", fmt.Errorf("ZOO_GEN1_FIXES=on: the config has no one-line `recent_change: {...}` section to put config_refs / facts_only into")
	}
	if strings.Contains(m[1], "config_refs") || strings.Contains(m[1], "facts_only") {
		return "", fmt.Errorf("ZOO_GEN1_FIXES=on: recent_change already sets config_refs / facts_only")
	}
	s = strings.Replace(s, m[0], "recent_change: {"+m[1]+", config_refs: true, facts_only: true}"+m[2], 1)
	var err error
	if s, err = blockKeys(s, "verify", "discriminating: true", "cure: true"); err != nil {
		return "", err
	}
	if s, err = blockKeys(s, "gate", "exclude_rollout_cures: true"); err != nil {
		return "", err
	}
	return s, nil
}

// blockKeys puts keys into the top-level section `<section>:` (a block section: right after its line, indented two
// spaces); a config without the section gets it as a one-line section. A one-line section, or one that already sets one
// of the keys, is an error.
func blockKeys(s, section string, keys ...string) (string, error) {
	for _, k := range keys {
		name, _, _ := strings.Cut(k, ":")
		if regexp.MustCompile(`(?m)^  ` + regexp.QuoteMeta(name) + `:`).MatchString(sectionBody(s, section)) {
			return "", fmt.Errorf("ZOO_GEN1_FIXES=on: %s.%s is already set", section, name)
		}
	}
	head := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(section) + `:(.*)$`)
	m := head.FindStringSubmatch(s)
	switch {
	case m == nil:
		return appendTop(s, section+": {"+strings.Join(keys, ", ")+"}"), nil
	case strings.TrimSpace(stripComment(m[1])) != "":
		return "", fmt.Errorf("ZOO_GEN1_FIXES=on: the config's %s: section is not a block section", section)
	}
	return strings.Replace(s, m[0], m[0]+"\n  "+strings.Join(keys, "\n  "), 1), nil
}

// sectionBody: the indented lines of the top-level block section `<section>:` ("" when there is none).
func sectionBody(s, section string) string {
	var out []string
	in := false
	for _, l := range strings.Split(s, "\n") {
		if l != "" && !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "#") {
			in = strings.HasPrefix(l, section+":")
			continue
		}
		if in {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func stripComment(s string) string {
	if i := strings.Index(s, "#"); i >= 0 {
		return s[:i]
	}
	return s
}

// appendTop adds a top-level line at the end of the config.
func appendTop(s, line string) string {
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s + line + "\n"
}

// actionAllowOn: ZOO_ACTION_ALLOW=<path> adds `action_policy: {allow: ...}` from that file (YAML: the allow section
// itself). The file is checked as the platform checks it (unknown keys, actions, wheres, ops); the config must not have
// an action_policy section of its own. "" / off = as rendered.
func actionAllowOn(rendered string, getenv func(string) string, readFile func(string) ([]byte, error)) (string, error) {
	path := strings.TrimSpace(getenv("ZOO_ACTION_ALLOW"))
	if path == "" || path == "off" {
		return rendered, nil
	}
	b, err := readFile(path)
	if err != nil {
		return "", fmt.Errorf("ZOO_ACTION_ALLOW: %w", err)
	}
	var a server.AllowConfig
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&a); err != nil {
		return "", fmt.Errorf("ZOO_ACTION_ALLOW %s: not an allow section: %w", path, err)
	}
	if err := server.CheckAllow(&a); err != nil {
		return "", fmt.Errorf("ZOO_ACTION_ALLOW %s: %w", path, err)
	}
	if regexp.MustCompile(`(?m)^action_policy:`).MatchString(rendered) {
		return "", fmt.Errorf("ZOO_ACTION_ALLOW: the config already has an action_policy: section")
	}
	// the file's own text, indented (not re-marshalled: an empty list — default: [], mitigations: [] — means "none"
	// and must not become an omitted key, which means "every")
	var body []string
	for _, l := range strings.Split(strings.TrimRight(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n"), "\n") {
		if strings.TrimSpace(l) == "---" {
			continue
		}
		if strings.Contains(l, "\t") {
			return "", fmt.Errorf("ZOO_ACTION_ALLOW %s: tabs in the file", path)
		}
		body = append(body, "    "+l)
	}
	return appendTop(rendered, "action_policy:\n  allow:\n"+strings.Join(body, "\n")), nil
}

// gen1EnvSummary: the switches of this file that are set, for the run's log.
func gen1EnvSummary(getenv func(string) string) string {
	var out []string
	for _, k := range []string{"ZOO_VOCAB", "ZOO_GEN1_FIXES", "ZOO_ACTION_ALLOW"} {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			out = append(out, k+"="+v)
		}
	}
	return strings.Join(out, " ")
}
