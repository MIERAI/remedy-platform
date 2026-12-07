package gitops

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// maxFieldPaths: how many changed field paths FieldPaths returns (a commit that rewrites a workload shows its
// first paths, then "…").
const maxFieldPaths = 24

// FieldPaths: the fields of a rendered workload that differ between two renders, as short paths a person reads
// ("replicas", "containers[web].image", "containers[web].env[WORK_TIME]", "volumes[tls]", "affinity",
// "containers[api].resources.limits.cpu"). The pod template is shown without its spec.template.spec prefix; named
// lists (containers, env, volumes, volumeMounts, ports) are keyed by name; env / volumes / volumeMounts / ports
// stop at the entry (the entry changed, added or removed). Values are never part of a path. Sorted; at most
// maxFieldPaths, the last one "…" when there were more. before / after nil → every field of the other one.
func FieldPaths(before, after map[string]any) []string {
	var out []string
	diffValue("", before, after, &out)
	sort.Strings(out)
	out = dedupe(out)
	if len(out) > maxFieldPaths {
		out = append(out[:maxFieldPaths:maxFieldPaths], "…")
	}
	return out
}

// listsKeyedAtEntry: lists of named entries whose entries are compared as a whole.
var listsKeyedAtEntry = map[string]bool{"env": true, "volumes": true, "volumeMounts": true, "ports": true, "envFrom": true, "volumeDevices": true}

// listsKeyedRecursive: lists of named entries compared field by field.
var listsKeyedRecursive = map[string]bool{"containers": true, "initContainers": true}

func diffValue(path string, a, b any, out *[]string) {
	if reflect.DeepEqual(a, b) {
		return
	}
	switch x := a.(type) {
	case map[string]any:
		if y, ok := b.(map[string]any); ok {
			keys := map[string]bool{}
			for k := range x {
				keys[k] = true
			}
			for k := range y {
				keys[k] = true
			}
			for k := range keys {
				if path == "" && (k == "status" || k == "apiVersion" || k == "kind") {
					continue
				}
				diffValue(join(path, k), x[k], y[k], out)
			}
			return
		}
	case []any:
		if y, ok := b.([]any); ok {
			leaf := leafName(path)
			if (listsKeyedAtEntry[leaf] || listsKeyedRecursive[leaf]) && named(x) && named(y) {
				ia, ib := byName(x), byName(y)
				names := map[string]bool{}
				for n := range ia {
					names[n] = true
				}
				for n := range ib {
					names[n] = true
				}
				for n := range names {
					p := fmt.Sprintf("%s[%s]", path, n)
					if listsKeyedAtEntry[leaf] {
						if !reflect.DeepEqual(ia[n], ib[n]) {
							*out = append(*out, p)
						}
						continue
					}
					diffValue(p, ia[n], ib[n], out)
				}
				return
			}
		}
	}
	if path == "" {
		path = "(object)"
	}
	*out = append(*out, path)
}

// join: a path segment; the pod template's spec / metadata lose their spec.template prefix.
func join(path, key string) string {
	p := key
	if path != "" {
		p = path + "." + key
	}
	switch p {
	case "spec.replicas":
		return "replicas"
	case "spec.template":
		return "template"
	case "template.spec":
		return ""
	}
	p = strings.TrimPrefix(p, "template.spec.")
	return strings.TrimPrefix(p, "spec.")
}

func leafName(path string) string {
	if i := strings.LastIndex(path, "."); i >= 0 {
		path = path[i+1:]
	}
	return path
}

func named(l []any) bool {
	for _, e := range l {
		m, ok := e.(map[string]any)
		if !ok {
			return false
		}
		if n, _ := m["name"].(string); n == "" {
			return false
		}
	}
	return true
}

func byName(l []any) map[string]any {
	m := map[string]any{}
	for _, e := range l {
		em := e.(map[string]any)
		m[em["name"].(string)] = e
	}
	return m
}

func dedupe(s []string) []string {
	var out []string
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}
