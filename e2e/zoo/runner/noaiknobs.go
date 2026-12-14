package main

// ZOO_NOAI_FIXES (2026-12-14): switches of the model-free path, a comma list of parts. Each part owns one top-level
// config section of its own and is applied by its entry in noaiParts (one entry per builder: diffdx, deploc and
// others add theirs here). Unset / off = the config as rendered, byte for byte. A part it does not know, or a config
// that already has the part's section, is an error.
//
//	peerdiff  peer_diff: {enabled: true} (context/peerdiff: unhealthy pods vs their healthy peers in the namespace;
//	          needs kube_state, uses workload_spec for the repository side)

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// noaiParts: part → how it changes the rendered config.
var noaiParts = map[string]func(string) (string, error){
	"peerdiff": func(s string) (string, error) {
		if regexp.MustCompile(`(?m)^peer_diff:`).MatchString(s) {
			return "", fmt.Errorf("ZOO_NOAI_FIXES peerdiff: the config already has a peer_diff: section")
		}
		if !regexp.MustCompile(`(?m)^kube_state:`).MatchString(s) {
			return "", fmt.Errorf("ZOO_NOAI_FIXES peerdiff: the config has no kube_state: section (peer_diff reads through it)")
		}
		return appendTop(s, "peer_diff: {enabled: true}"), nil
	},
}

func noaiPartNames() []string {
	var ks []string
	for k := range noaiParts {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// noaiFixesOn: the rendered config with the parts ZOO_NOAI_FIXES names, applied in sorted order.
func noaiFixesOn(rendered string, getenv func(string) string) (string, error) {
	v := strings.TrimSpace(getenv("ZOO_NOAI_FIXES"))
	if v == "" || v == "off" {
		return rendered, nil
	}
	want := map[string]bool{}
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		if _, ok := noaiParts[p]; !ok {
			return "", fmt.Errorf("ZOO_NOAI_FIXES=%q: want off or a comma list of %s", v, strings.Join(noaiPartNames(), ", "))
		}
		want[p] = true
	}
	s := rendered
	for _, p := range noaiPartNames() {
		if !want[p] {
			continue
		}
		var err error
		if s, err = noaiParts[p](s); err != nil {
			return "", err
		}
	}
	return s, nil
}
