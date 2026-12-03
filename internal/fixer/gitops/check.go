package gitops

import (
	"fmt"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// getPath: the scalar at keys inside plain values ("" when absent or not a scalar).
func getPath(m any, keys ...string) string {
	v := getAny(m, keys...)
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return ""
	case map[string]any, []any:
		return ""
	default:
		return fmt.Sprint(x)
	}
}

func getAny(m any, keys ...string) any {
	for _, k := range keys {
		mm, ok := m.(map[string]any)
		if !ok {
			return nil
		}
		m = mm[k]
	}
	return m
}

// merge: b deep-merged over a (maps merge, everything else replaces); a is not modified.
func merge(a, b any) any {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if !aok || !bok {
		if b == nil {
			return a
		}
		return b
	}
	out := map[string]any{}
	for k, v := range am {
		out[k] = v
	}
	for k, v := range bm {
		out[k] = merge(out[k], v)
	}
	return out
}

// setAny: keys = val in plain values (creating maps); returns the (possibly new) root.
func setAny(m any, val any, keys ...string) any {
	if len(keys) == 0 {
		return val
	}
	mm, ok := m.(map[string]any)
	if !ok {
		mm = map[string]any{}
	} else {
		cp := map[string]any{}
		for k, v := range mm {
			cp[k] = v
		}
		mm = cp
	}
	mm[keys[0]] = setAny(mm[keys[0]], val, keys[1:]...)
	return mm
}

// check validates the plan against the current effective container (base + this environment's
// overrides): growth bounds, requests ≤ limits after the change, probe handler and named ports.
func (p *plan) check(cont map[string]any, where string) error {
	switch p.op {
	case OpSetResources:
		for _, s := range p.settings {
			cur, ok := size(s.label, getPath(cont, s.path...))
			if p.mitigation && s.label == "limits.memory" && ok && s.size <= cur {
				return refuse(i18n.T("gx.mit-shrink"), s.label, getPath(cont, s.path...), s.value)
			}
			if ok && cur > 0 && s.size > cur*maxFactor {
				return refuse(i18n.T("gx.factor"), s.label, getPath(cont, s.path...), s.value, maxFactor)
			}
		}
		for _, r := range []string{"cpu", "memory"} {
			after := func(kind string) (int64, string, bool) {
				if s := p.find(kind + "." + r); s != nil {
					return s.size, s.value, true
				}
				q := getPath(cont, "resources", kind, r)
				n, ok := size(kind+"."+r, q)
				return n, q, ok
			}
			req, rq, rok := after("requests")
			lim, lq, lok := after("limits")
			if rok && lok && req > lim {
				return refuse(i18n.T("gx.req-gt-lim"), r, rq, r, lq)
			}
		}
	case OpSetProbe:
		probe, _ := getAny(cont, p.probe).(map[string]any)
		handler := p.find("httpGet.path") != nil || p.find("httpGet.port") != nil
		if probe == nil {
			if p.find("httpGet.path") == nil || p.find("httpGet.port") == nil {
				return refuse(i18n.T("gx.no-probe"), where, p.probe)
			}
		} else if handler && probe["httpGet"] == nil {
			var kinds []string
			for k := range probe {
				if k == "tcpSocket" || k == "exec" || k == "grpc" {
					kinds = append(kinds, k)
				}
			}
			sort.Strings(kinds)
			return refuse(i18n.T("gx.not-httpget"), where, p.probe, strings.Join(kinds, "/"))
		}
		if s := p.find("httpGet.port"); s != nil && !isDigits(s.value) {
			ports, _ := cont["ports"].([]any)
			found := false
			for _, x := range ports {
				if getPath(x, "name") == s.value {
					found = true
				}
			}
			if !found && len(ports) > 0 {
				return refuse(i18n.T("gx.no-port"), where, s.value)
			}
		}
	}
	return nil
}
