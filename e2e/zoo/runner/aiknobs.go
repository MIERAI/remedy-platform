package main

// Switches for the AI's investigation budget, so a comparison can change one thing and leave the rest of the config
// as it is (2026-12-11):
//
//	ZOO_AI_SAMPLES      ai.samples      independent diagnoses of the same symptom; more than 1 = ai.Vote: a conclusion only
//	                                    when most of them agree, otherwise "no conclusion" (default of the config: 1)
//	ZOO_AI_MAX_TURNS    ai.max_turns    how many times the model may ask for more evidence before it must conclude
//	ZOO_AI_MAX_QUERIES  ai.max_queries  how many evidence queries it may make in all
//
// Unset = the config as rendered. A value out of range, or a key the config does not have, is an error: a comparison
// that silently ran with the default would be a comparison of nothing.

import (
	"fmt"
	"github.com/MIERAI/remedy-platform/internal/source/kubeobj"
	"regexp"
	"strconv"
	"strings"
)

var aiKnobs = []struct {
	env, key string
	lo, hi   int
}{
	{"ZOO_AI_SAMPLES", "samples", 1, 9},
	{"ZOO_AI_MAX_TURNS", "max_turns", 1, 40},
	{"ZOO_AI_MAX_QUERIES", "max_queries", 1, 100},
}

var aiKeyRE = regexp.MustCompile(`^(\s+)([a-z_]+):\s*(\S+)(.*)$`)

// aiKnobsApply sets the keys named by the environment inside the top level `ai:` section of the rendered config.
func aiKnobsApply(rendered string, getenv func(string) string) (string, error) {
	want := map[string]string{}
	for _, k := range aiKnobs {
		v := strings.TrimSpace(getenv(k.env))
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < k.lo || n > k.hi {
			return "", fmt.Errorf("%s=%q: a whole number %d..%d", k.env, v, k.lo, k.hi)
		}
		want[k.key] = strconv.Itoa(n)
	}
	if len(want) == 0 {
		return rendered, nil
	}
	lines := strings.Split(rendered, "\n")
	in, done := false, map[string]bool{}
	for i, l := range lines {
		if !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "#") && strings.TrimSpace(l) != "" {
			in = strings.TrimSpace(l) == "ai:" // a top level key: are we in the ai section
			continue
		}
		if !in {
			continue
		}
		if m := aiKeyRE.FindStringSubmatch(l); m != nil && len(m[1]) == 2 {
			if v, ok := want[m[2]]; ok && !strings.HasPrefix(strings.TrimSpace(l), "#") {
				lines[i] = m[1] + m[2] + ": " + v + m[4]
				done[m[2]] = true
			}
		}
	}
	for k := range want {
		if !done[k] {
			return "", fmt.Errorf("the config's ai: section has no %q to set", k)
		}
	}
	return strings.Join(lines, "\n"), nil
}

func aiEnvSummary(getenv func(string) string) string {
	var out []string
	for _, k := range aiKnobs {
		if v := strings.TrimSpace(getenv(k.env)); v != "" {
			out = append(out, k.key+"="+v)
		}
	}
	return strings.Join(out, " ")
}

// kubeObjectsOn: ZOO_KUBE_OBJECTS=on adds the section that lets the AI read Kubernetes objects itself (source "kube"),
// with the same read-only kubeconfig as the logs section. An unknown value, or a config without that logs line to take
// the kubeconfig from, is an error.
func kubeObjectsOn(rendered string, getenv func(string) string) (string, error) {
	v := strings.TrimSpace(getenv("ZOO_KUBE_OBJECTS"))
	switch v {
	case "":
		return rendered, nil
	case "off":
		return stripSection(rendered, "kube_objects"), nil
	case "on":
	default:
		return "", fmt.Errorf("ZOO_KUBE_OBJECTS=%q: want on or off", v)
	}
	if strings.Contains(rendered, "\nkube_objects:") {
		return rendered, nil
	}
	re := regexp.MustCompile(`(?m)^logs: \{kubeconfig: ("[^"]*")\}.*$`)
	m := re.FindStringSubmatch(rendered)
	if m == nil {
		return "", fmt.Errorf("ZOO_KUBE_OBJECTS=on: the config has no `logs: {kubeconfig: ...}` line to take the kubeconfig from")
	}
	extra := ""
	if e := strings.TrimSpace(getenv("ZOO_KUBE_EXTRA_KINDS")); e != "" { // e.g. podchaos.chaos-mesh.org,networkchaos.chaos-mesh.org
		kinds := strings.Split(e, ",")
		if err := kubeobj.CheckExtra(kinds); err != nil {
			return "", fmt.Errorf("ZOO_KUBE_EXTRA_KINDS: %v", err)
		}
		extra = ", extra_kinds: [" + strings.Join(kinds, ", ") + "]"
	}
	return re.ReplaceAllString(rendered, "$0\nkube_objects: {kubeconfig: "+m[1]+extra+"}"), nil
}

// dbObserveOn: ZOO_DB_OBSERVE=on adds the section that lets the AI read what the database is doing now (source "pg"):
// the connection prefix is a kubectl exec into the zoo's postgres pod, with the same kubeconfig as the logs section.
func dbObserveOn(rendered string, getenv func(string) string, namespace string) (string, error) {
	v := strings.TrimSpace(getenv("ZOO_DB_OBSERVE"))
	switch v {
	case "":
		return rendered, nil
	case "off":
		return stripSection(rendered, "db_observe"), nil
	case "on":
	default:
		return "", fmt.Errorf("ZOO_DB_OBSERVE=%q: want on or off", v)
	}
	if strings.Contains(rendered, "\ndb_observe:") {
		return rendered, nil
	}
	if namespace == "" {
		return "", fmt.Errorf("ZOO_DB_OBSERVE=on: no namespace")
	}
	re := regexp.MustCompile(`(?m)^logs: \{kubeconfig: ("[^"]*")\}.*$`)
	m := re.FindStringSubmatch(rendered)
	if m == nil {
		return "", fmt.Errorf("ZOO_DB_OBSERVE=on: the config has no `logs: {kubeconfig: ...}` line to take the kubeconfig from")
	}
	line := "db_observe: {command: [kubectl, --kubeconfig, " + m[1] + ", -n, " + namespace + ", exec, deploy/postgres, --, psql, -U, app, -d, app]}"
	return re.ReplaceAllString(rendered, "$0\n"+line), nil
}

// externalActorsOn: ZOO_EXTERNAL_ACTORS=<kind,kind,...> adds the section that gives the AI the objects of those kinds in
// the symptom's namespace as a document, whenever one exists (e.g. podchaos.chaos-mesh.org), with the same read-only
// kubeconfig as the logs section. Empty or off = the config as rendered.
func externalActorsOn(rendered string, getenv func(string) string) (string, error) {
	v := strings.TrimSpace(getenv("ZOO_EXTERNAL_ACTORS"))
	if v == "" {
		return rendered, nil
	}
	if v == "off" {
		return stripSection(rendered, "external_actors"), nil
	}
	kinds := strings.Split(v, ",")
	if err := kubeobj.CheckExtra(kinds); err != nil {
		return "", fmt.Errorf("ZOO_EXTERNAL_ACTORS: %v", err)
	}
	if strings.Contains(rendered, "\nexternal_actors:") {
		return rendered, nil
	}
	re := regexp.MustCompile(`(?m)^logs: \{kubeconfig: ("[^"]*")\}.*$`)
	m := re.FindStringSubmatch(rendered)
	if m == nil {
		return "", fmt.Errorf("ZOO_EXTERNAL_ACTORS: the config has no `logs: {kubeconfig: ...}` line to take the kubeconfig from")
	}
	return re.ReplaceAllString(rendered, "$0\nexternal_actors: {kubeconfig: "+m[1]+", kinds: ["+strings.Join(kinds, ", ")+"]}"), nil
}

// aiChallengeOn: ZOO_AI_CHALLENGE=revise|block adds `challenge: <mode>` to the ai: section (the independent reviewer of the
// conclusion, internal/ai/challenge.go). Empty or off = the config as rendered; another value, or a config without
// `max_queries:` in its ai: section to put the line after, is an error.
func aiChallengeOn(rendered string, getenv func(string) string) (string, error) {
	v := strings.TrimSpace(getenv("ZOO_AI_CHALLENGE"))
	switch v {
	case "", "off":
		return rendered, nil
	case "revise", "block":
	default:
		return "", fmt.Errorf("ZOO_AI_CHALLENGE=%q: want revise, block or off", v)
	}
	if strings.Contains(rendered, "\n  challenge:") {
		return rendered, nil
	}
	re := regexp.MustCompile(`(?m)^(  max_queries: .*)$`)
	if !re.MatchString(rendered) {
		return "", fmt.Errorf("ZOO_AI_CHALLENGE: the config's ai: section has no max_queries line to put it after")
	}
	return re.ReplaceAllString(rendered, "$1\n  challenge: "+v), nil
}

// stripSection removes the top-level line `<key>: ...` (a one-line section) from the rendered config; a config without it is returned as it is.
func stripSection(rendered, key string) string {
	return regexp.MustCompile(`(?m)^`+regexp.QuoteMeta(key)+`: .*\n?`).ReplaceAllString(rendered, "")
}

// observeRestricted: ZOO_OBSERVE_LEVEL=restricted takes the role-parity flags out of the rendered config (kube_objects broad/raw,
// db_observe free_sql/raw): the model then has only the kind list, the fixed database queries and the masking, the
// "present evidence" condition. Empty or parity = the template as it is. Another value is an error.
func observeRestricted(rendered string, getenv func(string) string) (string, error) {
	switch v := strings.TrimSpace(getenv("ZOO_OBSERVE_LEVEL")); v {
	case "", "parity":
		return rendered, nil
	case "restricted":
		rendered = strings.ReplaceAll(rendered, ", broad: true, raw: true", "")
		rendered = strings.ReplaceAll(rendered, ", free_sql: true, raw: true", "")
		return rendered, nil
	default:
		return "", fmt.Errorf("ZOO_OBSERVE_LEVEL=%q: want parity or restricted", v)
	}
}
