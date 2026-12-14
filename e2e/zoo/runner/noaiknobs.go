package main

// ZOO_NOAI_FIXES (2026-12-14): switches of the model-free path, on (all) or a comma list of
//
//	deploc  dep_localization: {source: prometheus} (internal/deploc: the dependency graph from the repository, health
//	        from the Kubernetes API and Prometheus, the deepest unhealthy workload whose dependencies are healthy; a
//	        report-only conclusion naming it when no rule matched and no model is configured). Needs kube_state and
//	        workload_spec: true in the config (the zoo's has both).
//
// Each part puts its own small block into the config. Unset / off = the config as rendered, byte for byte. A part it
// does not know, or a config the block cannot be put into, is an error.

import (
	"fmt"
	"regexp"
	"strings"
)

// noaiFixParts: each part and the top-level block it adds (key, line).
var noaiFixParts = []struct{ name, key, line string }{
	{"deploc", "dep_localization", "dep_localization: {source: prometheus}"},
}

func noaiFixesWanted(v string) (map[string]bool, error) {
	want := map[string]bool{}
	var names []string
	for _, p := range noaiFixParts {
		names = append(names, p.name)
	}
	switch v = strings.TrimSpace(v); v {
	case "", "off":
		return want, nil
	case "on":
		for _, n := range names {
			want[n] = true
		}
		return want, nil
	}
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		known := false
		for _, n := range names {
			known = known || p == n
		}
		if !known {
			return nil, fmt.Errorf("ZOO_NOAI_FIXES=%q: want on, off or a comma list of %s", v, strings.Join(names, ", "))
		}
		want[p] = true
	}
	return want, nil
}

// noaiFixesOn: the rendered config with the blocks ZOO_NOAI_FIXES names. "" / off = as rendered.
func noaiFixesOn(rendered string, getenv func(string) string) (string, error) {
	want, err := noaiFixesWanted(getenv("ZOO_NOAI_FIXES"))
	if err != nil || len(want) == 0 {
		return rendered, err
	}
	s := rendered
	for _, p := range noaiFixParts {
		if !want[p.name] {
			continue
		}
		if regexp.MustCompile(`(?m)^` + p.key + `:`).MatchString(s) {
			return "", fmt.Errorf("ZOO_NOAI_FIXES %s: the config already has a %s: section", p.name, p.key)
		}
		if p.name == "deploc" {
			if !regexp.MustCompile(`(?m)^kube_state:`).MatchString(s) || !regexp.MustCompile(`(?m)^workload_spec:\s*true\b`).MatchString(s) {
				return "", fmt.Errorf("ZOO_NOAI_FIXES deploc: the config needs kube_state and workload_spec: true")
			}
		}
		s = appendTop(s, p.line)
	}
	return s, nil
}
