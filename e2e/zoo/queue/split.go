package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
)

// ScItem is one scenario as the split rule sees it.
type ScItem struct {
	ID        string
	Category  string
	Exclusive bool
}

var (
	idRE   = regexp.MustCompile(`(?m)^id:\s*(\S+)`)
	catRE  = regexp.MustCompile(`(?m)^category:\s*(\S+)`)
	exclRE = regexp.MustCompile(`(?m)^exclusive:\s*true`)
)

// LoadScenarios reads id / category / exclusive from the *.yaml files of a directory (file name order).
func LoadScenarios(dir string) ([]ScItem, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var out []ScItem
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		m := idRE.FindSubmatch(b)
		if m == nil {
			continue
		}
		it := ScItem{ID: string(m[1]), Category: "none", Exclusive: exclRE.Match(b)}
		if c := catRE.FindSubmatch(b); c != nil {
			it.Category = string(c[1])
		}
		out = append(out, it)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no scenarios in %s", dir)
	}
	return out, nil
}

// Split deals scenarios out to the given labels (the zoo-split rule, deterministic, no randomness): group by category
// (controls: none), groups sorted by name, scenarios by id inside a group, dealt alternately, group k starting with
// label k mod N. Run order per label: round robin over its categories, exclusive scenarios last.
func Split(items []ScItem, labels []string) map[string][]string {
	groups := map[string][]ScItem{}
	for _, it := range items {
		groups[it.Category] = append(groups[it.Category], it)
	}
	cats := sortedKeys(groups)
	dealt := map[string]map[string][]ScItem{}
	for _, l := range labels {
		dealt[l] = map[string][]ScItem{}
	}
	for k, cat := range cats {
		g := groups[cat]
		sort.Slice(g, func(i, j int) bool { return g[i].ID < g[j].ID })
		for i, it := range g {
			l := labels[(k+i)%len(labels)]
			dealt[l][cat] = append(dealt[l][cat], it)
		}
	}
	out := map[string][]string{}
	for _, l := range labels {
		dc := dealt[l]
		var normal, excl []string
		for r := 0; ; r++ {
			any := false
			for _, c := range sortedKeys(dc) {
				if r < len(dc[c]) {
					any = true
					if dc[c][r].Exclusive {
						excl = append(excl, dc[c][r].ID)
					} else {
						normal = append(normal, dc[c][r].ID)
					}
				}
			}
			if !any {
				break
			}
		}
		out[l] = append(normal, excl...)
	}
	return out
}

// ShardLabels names the shards of a job: s0, s1, ...
func ShardLabels(n int) []string {
	l := make([]string, n)
	for i := range l {
		l[i] = fmt.Sprintf("s%d", i)
	}
	return l
}

// ShardIDs: the scenario ids of one shard of a job (optionally restricted to a subset first).
func ShardIDs(items []ScItem, only []string, shards, shard int) []string {
	if len(only) > 0 {
		keep := map[string]bool{}
		for _, o := range only {
			keep[o] = true
		}
		var f []ScItem
		for _, it := range items {
			if keep[it.ID] {
				f = append(f, it)
			}
		}
		items = f
	}
	if shards >= len(items) {
		// one scenario per task (2026-12-09: with lane-level pull a free lane takes the next pending task, so a task of
		// one scenario never ties scenarios to a batch; the category round-robin left shards empty and others with 2-3)
		sort.Slice(items, func(a, b int) bool { return items[a].ID < items[b].ID })
		if shard < len(items) {
			return []string{items[shard].ID}
		}
		return nil
	}
	l := ShardLabels(shards)
	return Split(items, l)[l[shard]]
}
