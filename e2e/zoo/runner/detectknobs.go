package main

// ZOO_DETECT_FIXES (2026-12-14): the platform switches against three detection gaps of the gen2 examination, each one
// key of the rendered remedy.yaml:
//
//	cluster_wide  kube_state.cluster_wide: true — foreign workloads of other namespaces that take the capacity the
//	              namespace's Pending pods need, cluster-level admission objects changed shortly before
//	upstream      recent_change.upstream: true (and workload_spec: true) — the change facts of the workloads the target
//	              depends on
//	resync_cause  verify.resync_cause: true — a resolved resync whose object no longer differs records a check of the
//	              cause (verified cause / cure cause_removed)
//
// ZOO_DETECT_FIXES=on turns on all three, or a comma list names some. Unset (or off) = the config as rendered, byte for
// byte. An unknown part, or a config the key cannot be put into, is an error.

import (
	"fmt"
	"regexp"
	"strings"
)

var detectFixParts = []string{"cluster_wide", "upstream", "resync_cause"}

func detectFixesWanted(v string) (map[string]bool, error) {
	want := map[string]bool{}
	switch v = strings.TrimSpace(v); v {
	case "", "off":
		return want, nil
	case "on":
		for _, p := range detectFixParts {
			want[p] = true
		}
		return want, nil
	}
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		known := false
		for _, k := range detectFixParts {
			known = known || p == k
		}
		if !known {
			return nil, fmt.Errorf("ZOO_DETECT_FIXES=%q: want on, off or a comma list of %s", v, strings.Join(detectFixParts, ", "))
		}
		want[p] = true
	}
	return want, nil
}

// detectFixesOn applies ZOO_DETECT_FIXES to the rendered config.
func detectFixesOn(rendered string, getenv func(string) string) (string, error) {
	want, err := detectFixesWanted(getenv("ZOO_DETECT_FIXES"))
	if err != nil || len(want) == 0 {
		return rendered, err
	}
	s := rendered
	if want["cluster_wide"] {
		if s, err = oneLineKey(s, "kube_state", "cluster_wide: true"); err != nil {
			return "", err
		}
	}
	if want["upstream"] {
		ws := regexp.MustCompile(`(?m)^workload_spec:.*$`)
		switch m := ws.FindString(s); {
		case m == "":
			s = appendTop(s, "workload_spec: true")
		case !regexp.MustCompile(`^workload_spec:\s*true\b`).MatchString(m):
			s = ws.ReplaceAllString(s, "workload_spec: true")
		}
		if s, err = oneLineKey(s, "recent_change", "upstream: true"); err != nil {
			return "", err
		}
	}
	if want["resync_cause"] {
		if !regexp.MustCompile(`(?m)^kube_state:`).MatchString(s) || !regexp.MustCompile(`(?m)^workload_spec:\s*true\b`).MatchString(s) {
			return "", fmt.Errorf("ZOO_DETECT_FIXES: resync_cause needs kube_state and workload_spec: true in the config")
		}
		if regexp.MustCompile(`(?m)^  resync_cause:`).MatchString(sectionBody(s, "verify")) {
			return "", fmt.Errorf("ZOO_DETECT_FIXES: verify.resync_cause is already set")
		}
		head := regexp.MustCompile(`(?m)^verify:(.*)$`)
		switch m := head.FindStringSubmatch(s); {
		case m == nil:
			s = appendTop(s, "verify: {resync_cause: true}")
		case strings.TrimSpace(stripComment(m[1])) != "":
			return "", fmt.Errorf("ZOO_DETECT_FIXES: the config's verify: section is not a block section")
		default:
			s = strings.Replace(s, m[0], m[0]+"\n  resync_cause: true", 1)
		}
	}
	return s, nil
}

// oneLineKey puts key into the one-line top-level section `<section>: {...}`.
func oneLineKey(s, section, key string) (string, error) {
	name, _, _ := strings.Cut(key, ":")
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(section) + `: \{(.*)\}(.*)$`)
	m := re.FindStringSubmatch(s)
	if m == nil {
		return "", fmt.Errorf("ZOO_DETECT_FIXES: the config has no one-line `%s: {...}` section to put %s into", section, name)
	}
	if regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `:`).MatchString(m[1]) {
		return "", fmt.Errorf("ZOO_DETECT_FIXES: %s.%s is already set", section, name)
	}
	return strings.Replace(s, m[0], section+": {"+m[1]+", "+key+"}"+m[2], 1), nil
}
