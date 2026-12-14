package main

// ZOO_NOAI_FIXES (2026-12-14): switches of the model-free path, on or a comma list of parts. Each part lives in its
// own file noaiknobs_<part>.go and registers itself (noaiPart): the name, the top-level block it adds, what the config
// must already have, its place in the order (the order the engine's model-free stages run: diffdx, peerdiff, deploc)
// and whether on includes it (on keeps meaning what jobs already queued with it meant: parts added later are only
// turned on by name).
//
// Each part puts its own small block into the config. Unset / off = the config as rendered, byte for byte. A part it
// does not know, or a config the block cannot be put into, is an error.

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// noaiPart: one part of ZOO_NOAI_FIXES.
type noaiPart struct {
	name, key, line string
	order           int  // the block's place in the config (and the stage's in the engine)
	inOn            bool // on turns it on
	check           func(rendered string) error
}

var noaiRegistry = map[string]noaiPart{}

// registerNoAIPart: called from each part's file (init).
func registerNoAIPart(p noaiPart) {
	if _, dup := noaiRegistry[p.name]; dup {
		panic("ZOO_NOAI_FIXES: part " + p.name + " registered twice")
	}
	noaiRegistry[p.name] = p
}

// noaiParts: the registered parts in order.
func noaiParts() []noaiPart {
	var out []noaiPart
	for _, p := range noaiRegistry {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].order != out[j].order {
			return out[i].order < out[j].order
		}
		return out[i].name < out[j].name
	})
	return out
}

func noaiFixesWanted(v string) (map[string]bool, error) {
	want := map[string]bool{}
	var names []string
	for _, p := range noaiParts() {
		names = append(names, p.name)
	}
	switch v = strings.TrimSpace(v); v {
	case "", "off":
		return want, nil
	case "on":
		for _, p := range noaiParts() {
			if p.inOn {
				want[p.name] = true
			}
		}
		return want, nil
	}
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		if _, ok := noaiRegistry[p]; !ok {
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
	for _, p := range noaiParts() {
		if !want[p.name] {
			continue
		}
		if regexp.MustCompile(`(?m)^` + p.key + `:`).MatchString(s) {
			return "", fmt.Errorf("ZOO_NOAI_FIXES %s: the config already has a %s: section", p.name, p.key)
		}
		if p.check != nil {
			if err := p.check(s); err != nil {
				return "", fmt.Errorf("ZOO_NOAI_FIXES %s: %w", p.name, err)
			}
		}
		s = appendTop(s, p.line)
	}
	return s, nil
}

var (
	noaiKubeStateRe    = regexp.MustCompile(`(?m)^kube_state:`)
	noaiWorkloadSpecRe = regexp.MustCompile(`(?m)^workload_spec:\s*true\b`)
)
