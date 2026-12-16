package gitops

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"strings"
)

// The cause check of a revert-change (verify.revert_cause): after the revert is live, the change the culprit commit
// made to the workload must be gone from the live object — every field the commit changed shows the value from before
// the commit again. The values come from the repository (the workload rendered at the commit's parent and at the
// commit) and from the cluster (the live object, read by the caller); this file only renders and compares.

// CommitChange: one commit's change to a workload, rendered.
type CommitChange struct {
	Commit string         // full hash
	Before map[string]any // the workload rendered at the commit's parent
	After  map[string]any // the workload rendered at the commit
	Now    map[string]any // the workload rendered at the working copy's HEAD (after the revert merged: Before again)
	Paths  []string       // FieldPaths(Before, After)
	Others []string       // other rendered objects the commit changed in this environment ("Kind/name")
}

var shortHashRe = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// RenderCommit renders a workload around one commit of a working copy (commit: a hash, short or full).
func RenderCommit(workdir, namespace, name, commit string) (CommitChange, error) {
	if !shortHashRe.MatchString(commit) {
		return CommitChange{}, fmt.Errorf("gitops: %q is not a commit hash", commit)
	}
	loc, err := resolve(workdir, namespace, name)
	if err != nil {
		return CommitChange{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*renderTimeout)
	defer cancel()
	h := history{ctx: ctx, workdir: workdir, loc: loc}
	full, err := h.git("rev-parse", "--verify", commit+"^{commit}")
	if err != nil {
		return CommitChange{}, err
	}
	before, err := h.render(full + "^")
	if err != nil {
		return CommitChange{}, fmt.Errorf("gitops: render %.12s^: %w", full, err)
	}
	after, err := h.render(full)
	if err != nil {
		return CommitChange{}, fmt.Errorf("gitops: render %.12s: %w", full, err)
	}
	now, err := h.render("")
	if err != nil {
		return CommitChange{}, fmt.Errorf("gitops: render HEAD: %w", err)
	}
	c := CommitChange{Commit: full, Before: pick(before, loc), After: pick(after, loc), Now: pick(now, loc),
		Others: changedOthers(before, after, loc)}
	if c.Before == nil || c.After == nil || c.Now == nil {
		return CommitChange{}, fmt.Errorf("gitops: workload %s is not rendered at %.12s^, %.12s and HEAD", name, full, full)
	}
	c.Paths = FieldPaths(c.Before, c.After)
	return c, nil
}

// RevertRemaining: the fields of the commit's change still present, each with why (empty = the change is gone).
// For every changed path: the repository now (HEAD) must hold the value from before the commit — else the revert
// did not undo this commit; and the live object must hold it — a field the commit set and that existed before must
// show the old value (fields the API server adds are allowed), a field the commit added must be absent or no longer
// carry the commit's value (an API default may be there). A change that cannot be told field by field (too many paths,
// other objects changed too) is reported as one remaining entry: no claim that the cause is gone.
func RevertRemaining(c CommitChange, live map[string]any) []string {
	if live == nil {
		return []string{"live object not found"}
	}
	if len(c.Paths) == 0 {
		return []string{"the commit changed no field of the workload"}
	}
	if len(c.Others) > 0 {
		return []string{"the commit also changed " + strings.Join(c.Others, ", ") + " (not checked field by field)"}
	}
	var out []string
	for _, p := range c.Paths {
		if p == "…" {
			return append(out, "the commit changed more fields than are compared")
		}
		segs, ok := locate(p, c.Before, c.After)
		if !ok {
			out = append(out, p+": path not resolved")
			continue
		}
		vb, inBefore := valueAt(c.Before, segs)
		va, _ := valueAt(c.After, segs)
		vn, inNow := valueAt(c.Now, segs)
		vl, inLive := valueAt(live, segs)
		switch {
		case inBefore != inNow || (inBefore && !reflect.DeepEqual(vb, vn)):
			out = append(out, p+": the repository does not hold the value from before the commit")
		case inBefore && (!inLive || !covers(vb, vl)):
			out = append(out, p+": live value differs from the value before the commit")
		case !inBefore && inLive && covers(va, vl):
			out = append(out, p+": live object still has the value the commit set")
		}
	}
	return out
}

// segment: one step of a full path — a map key, optionally an entry of a named list (name != "").
type segment struct{ key, name string }

var segRe = regexp.MustCompile(`^([^\[\]]+)(?:\[([^\[\]]+)\])?$`)

// locate: the full path of a FieldPaths path. Pod template fields have no prefix (spec.template.spec), workload spec
// fields neither (spec), "template.…" is under spec, "metadata.…" is the object's own.
func locate(p string, objs ...map[string]any) ([]segment, bool) {
	var segs []segment
	for _, part := range strings.Split(p, ".") {
		m := segRe.FindStringSubmatch(part)
		if m == nil {
			return nil, false
		}
		segs = append(segs, segment{key: m[1], name: m[2]})
	}
	pod := []segment{{key: "spec"}, {key: "template"}, {key: "spec"}}
	spec := []segment{{key: "spec"}}
	switch {
	case p == "replicas" || segs[0].key == "template":
		return append(spec, segs...), true
	case segs[0].key == "metadata":
		return segs, true
	}
	for _, root := range [][]segment{pod, spec} {
		for _, o := range objs {
			if parent, ok := valueAt(o, root); ok {
				if pm, ok := parent.(map[string]any); ok {
					if _, ok := pm[segs[0].key]; ok {
						return append(append([]segment{}, root...), segs...), true
					}
				}
			}
		}
	}
	return nil, false
}

// valueAt: the value at a full path (named list entries by their name).
func valueAt(o map[string]any, segs []segment) (any, bool) {
	var cur any = o
	for _, s := range segs {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[s.key]; !ok {
			return nil, false
		}
		if s.name == "" {
			continue
		}
		l, ok := cur.([]any)
		if !ok {
			return nil, false
		}
		found := false
		for _, e := range l {
			if em, ok := e.(map[string]any); ok && fmt.Sprint(em["name"]) == s.name {
				cur, found = e, true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return cur, true
}

// covers: got holds want — every field want sets has the same value in got (got may have more: API defaults);
// scalars compared by their text (a rendered 2 and a live 2.0 are the same).
func covers(want, got any) bool {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range w {
			gv, ok := g[k]
			if !ok || !covers(v, gv) {
				return false
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for i := range w {
			if !covers(w[i], g[i]) {
				return false
			}
		}
		return true
	case nil:
		return got == nil
	}
	return fmt.Sprint(want) == fmt.Sprint(got)
}
