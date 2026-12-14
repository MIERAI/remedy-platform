package gitops

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// SurfaceField: the Fields key through which the platform tells revert-change the fix surface of the conclusion
// (field names only, comma-separated; axisrules.FixSurface). Present only when the partial revert is switched on
// (propose.partial_revert). Absent or empty: the whole commit is reverted, exactly as before.
const SurfaceField = "remedy_fix_surface"

// Partial revert (design §6.16). A commit often carries changes that have nothing to do with the fault. When the
// fields the commit changed are partly inside the conclusion's fix surface and partly outside it, only the hunks
// of the commit whose effect on the rendered workload is inside the surface are undone; the rest stays. It is done
// only when the two kinds can be told apart reliably, every step checked by rendering:
//   - the commit only modifies files (no add / delete / rename / mode / binary change) and changes no other rendered
//     object besides the workload;
//   - each hunk, undone on its own, changes workload fields of one kind only (all inside, all outside, or none);
//   - with all the inside hunks undone, the workload differs from the revision before the commit in exactly the
//     fields outside the surface, and every other object renders as before;
//   - the result applies to the working copy and renders the same there.
//
// Anything else: partialResult.why names the reason and revertChange falls back to the whole revert, as without the
// switch. Values never leave this file: only field paths (FieldPaths) are reported.
//
// The guard (three rules, whole revert whenever in doubt): the surface comes from the diagnosis, and a diagnosis that
// names the wrong place makes "inside the surface" the wrong half of the commit — undoing it leaves the real fault in.
// So a change is kept only when no fault could come from it at all:
//  1. every kept field is outside the fix surface of every place (axisrules.FaultRelated false: deployment metadata,
//     rollout strategy, minReadySeconds, ...) → the partial revert may go on;
//  2. a kept field in any place's surface (resources, probes, env, volumes, scheduling, image, ports, pod template
//     metadata, a whole container, ...) → whole revert (gx.partial.why.guard);
//  3. anything that cannot be judged reliably → whole revert: a ConfigMap the workload references changed (even when
//     every workload field is inside the surface: gx.partial.why.others), a kept change that alters the pod spec in a
//     way no surface names (gx.partial.why.podspec), the field list cut, files added / removed, hunks that mix both
//     kinds or do not apply or do not render, a render that is not what the split promised.

// partialResult: what a partial revert did, or why it could not.
type partialResult struct {
	reverted []string // field paths undone (inside the surface)
	kept     []string // field paths left as the commit made them (outside the surface)
	why      string   // not done: the i18n key of the reason ("" with reverted empty = not applicable, silent)
}

// hunk: one hunk of the reverse patch (the commit's change turned back), with the file header it belongs to.
type hunk struct {
	file   string
	header string // "diff --git" … "+++" lines
	body   string // "@@ … @@" and its lines
}

func (h hunk) patch() string { return h.header + h.body }

// splitPatch: a unified diff as hunks per file. ok false when it holds anything but plain modifications.
func splitPatch(diff string) (hunks []hunk, ok bool) {
	lines := strings.SplitAfter(diff, "\n")
	var cur *hunk
	var header strings.Builder
	file := ""
	inHeader := false
	flush := func() {
		if cur != nil {
			hunks = append(hunks, *cur)
			cur = nil
		}
	}
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "diff --git "):
			flush()
			header.Reset()
			header.WriteString(l)
			inHeader = true
			f := strings.Fields(l)
			if len(f) == 4 {
				file = strings.TrimPrefix(f[3], "b/")
			}
		case inHeader && strings.HasPrefix(l, "@@"):
			inHeader = false
			cur = &hunk{file: file, header: header.String(), body: l}
		case inHeader:
			if strings.HasPrefix(l, "index ") || strings.HasPrefix(l, "--- ") || strings.HasPrefix(l, "+++ ") {
				header.WriteString(l)
				continue
			}
			if l == "" {
				continue
			}
			return nil, false // mode / rename / binary / new / deleted file
		case cur != nil && strings.HasPrefix(l, "@@"):
			hdr := cur.header
			flush()
			cur = &hunk{file: file, header: hdr, body: l}
		case cur != nil:
			cur.body += l
		}
	}
	flush()
	return hunks, len(hunks) > 0
}

// gitIn: git in dir with an optional patch on stdin.
func (h history) gitIn(dir, stdin string, args ...string) (string, error) {
	cmd := exec.CommandContext(h.ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-C", dir}, args...)...)
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var errb, outb bytes.Buffer
	cmd.Stderr, cmd.Stdout = &errb, &outb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return outb.String(), nil
}

// snapshot: the application directory at HEAD, extracted into a temporary directory (without a .git: patches are
// tried there, never on the working copy).
func (h history) snapshot() (string, func(), error) {
	tmp, err := os.MkdirTemp("", "remedy-partial-")
	if err != nil {
		return "", nil, err
	}
	done := func() { os.RemoveAll(tmp) }
	arch, err := exec.CommandContext(h.ctx, "git", "-c", "core.hooksPath=/dev/null", "-C", h.workdir, "archive", "--format=tar", "HEAD", "--", h.loc.app.Dir).Output()
	if err != nil {
		done()
		return "", nil, err
	}
	x := exec.CommandContext(h.ctx, "tar", "-x", "-C", tmp)
	x.Stdin = bytes.NewReader(arch)
	if err := x.Run(); err != nil {
		done()
		return "", nil, err
	}
	return tmp, done, nil
}

func pathSet(p []string) map[string]bool {
	m := map[string]bool{}
	for _, x := range p {
		m[x] = true
	}
	return m
}

// partialRevert: undo the hunks of commit culprit that are inside the surface. before / after: the renders before
// and at the commit. On success the working copy holds the undo (staged); on any failure it is untouched.
func (h history) partialRevert(culprit string, before, after []map[string]any, surface []string, cms []string) partialResult {
	bw, aw := pick(before, h.loc), pick(after, h.loc)
	paths := FieldPaths(bw, aw)
	var in, out []string
	for _, p := range paths {
		if p == "…" {
			return partialResult{kept: append(paths[:len(paths):len(paths)], cms...), why: "gx.partial.why.paths"}
		}
		if axisrules.PathFits(p, surface) {
			in = append(in, p)
		} else {
			out = append(out, p)
		}
	}
	fail := func(why string) partialResult { return partialResult{kept: out, why: why} }
	if len(cms) > 0 { // rule 3: a referenced ConfigMap changed with the workload; checked first so it is never silent
		return partialResult{kept: append(append([]string(nil), out...), cms...), why: "gx.partial.why.others"}
	}
	if len(out) == 0 {
		return partialResult{} // the commit only changed what the fault's fix surface covers: the whole revert is the same
	}
	if len(in) == 0 {
		return fail("gx.partial.why.nofix")
	}
	for _, p := range out { // rules 1 and 2: keep only changes no fault can come from
		if axisrules.FaultRelated(p) {
			return fail("gx.partial.why.guard")
		}
	}
	if st, err := h.git("diff", "--name-status", "-M", culprit+"^", culprit); err != nil {
		return fail("gx.partial.why.nodiff")
	} else {
		for _, l := range strings.Split(st, "\n") {
			if l != "" && !strings.HasPrefix(l, "M\t") {
				return fail("gx.partial.why.unsupported")
			}
		}
	}
	diff, err := h.gitIn(h.workdir, "", "diff", "-U1", "--no-color", "--no-ext-diff", "--no-renames", culprit, culprit+"^")
	if err != nil {
		return fail("gx.partial.why.nodiff")
	}
	hunks, ok := splitPatch(diff)
	if !ok {
		return fail("gx.partial.why.unsupported")
	}
	tmp, done, err := h.snapshot()
	if err != nil {
		return fail("gx.partial.why.nodiff")
	}
	defer done()
	base, _, err := renderEnv(tmp, h.loc)
	if err != nil || !reflect.DeepEqual(pick(base, h.loc), aw) {
		return fail("gx.partial.why.hunk")
	}
	// classify every hunk by its effect on the workload when it is undone on its own
	var selected []hunk
	for _, hk := range hunks {
		if _, err := h.gitIn(tmp, hk.patch(), "apply"); err != nil {
			return fail("gx.partial.why.apply")
		}
		objs, _, rerr := renderEnv(tmp, h.loc)
		_, uerr := h.gitIn(tmp, hk.patch(), "apply", "-R")
		if rerr != nil || uerr != nil {
			return fail("gx.partial.why.hunk")
		}
		hasIn, hasOut := false, false
		for _, p := range FieldPaths(aw, pick(objs, h.loc)) {
			if p == "…" {
				return fail("gx.partial.why.paths")
			}
			if axisrules.PathFits(p, surface) {
				hasIn = true
			} else {
				hasOut = true
			}
		}
		switch {
		case hasIn && hasOut:
			return fail("gx.partial.why.mixed")
		case hasIn:
			selected = append(selected, hk)
		}
	}
	if len(selected) == 0 {
		return fail("gx.partial.why.hunk")
	}
	patch := joinPatch(selected)
	if _, err := h.gitIn(tmp, patch, "apply"); err != nil {
		return fail("gx.partial.why.apply")
	}
	res, _, err := renderEnv(tmp, h.loc)
	if err != nil || !h.expected(before, res, out) {
		return fail("gx.partial.why.verify")
	}
	if !reflect.DeepEqual(podSpec(pick(before, h.loc)), podSpec(pick(res, h.loc))) {
		return fail("gx.partial.why.podspec") // rule 3: a kept change reaches the pods through a field no surface names
	}
	// the working copy: staged like `git revert --no-commit`, then the real render must agree
	if _, err := h.gitIn(h.workdir, patch, "apply", "--index"); err != nil {
		return fail("gx.partial.why.apply")
	}
	if now, err := h.render(""); err != nil || !h.expected(before, now, out) {
		_, _ = h.gitIn(h.workdir, patch, "apply", "-R", "--index")
		return fail("gx.partial.why.verify")
	}
	return partialResult{reverted: in, kept: out}
}

// podSpec: the pod template's spec of a rendered workload (nil when it has none).
func podSpec(o map[string]any) any {
	spec, _ := o["spec"].(map[string]any)
	tpl, _ := spec["template"].(map[string]any)
	return tpl["spec"]
}

// expected: render res is "the revision before the commit, except the fields outside the surface": the workload
// differs from before in exactly the outside paths, and every other object is as before.
func (h history) expected(before, res []map[string]any, out []string) bool {
	if !reflect.DeepEqual(pathSet(FieldPaths(pick(before, h.loc), pick(res, h.loc))), pathSet(out)) {
		return false
	}
	ib, ir := indexObjects(before), indexObjects(res)
	self := ""
	if t := pick(before, h.loc); t != nil {
		self = objectKey(t)
	}
	if len(ib) != len(ir) {
		return false
	}
	for k, o := range ib {
		if k != self && !reflect.DeepEqual(o, ir[k]) {
			return false
		}
	}
	return true
}

// joinPatch: hunks as one patch, files in the order of their first hunk, hunks of a file under one header.
func joinPatch(hs []hunk) string {
	var order []string
	byFile := map[string][]hunk{}
	for _, hk := range hs {
		if _, ok := byFile[hk.file]; !ok {
			order = append(order, hk.file)
		}
		byFile[hk.file] = append(byFile[hk.file], hk)
	}
	var b strings.Builder
	for _, f := range order {
		b.WriteString(byFile[f][0].header)
		for _, hk := range byFile[f] {
			b.WriteString(hk.body)
		}
	}
	return b.String()
}

// partialSurface: the surface the platform sent (SurfaceField), sorted; nil = whole revert.
func partialSurface(fields map[string]any) []string {
	s, _ := fields[SurfaceField].(string)
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}

// partialNote: the summary of a finished partial revert, or of a whole revert that was asked to be partial but
// could not separate the changes ("" when the partial request did not apply: the summary is then the old one).
func partialSummary(r partialResult, short, subject, name string, changed []string) string {
	return i18n.T("gx.revert-change.partial", short, subject, strings.Join(r.reverted, ", "), name, strings.Join(r.kept, ", "), strings.Join(changed, ", "))
}

func wholeNote(r partialResult) string {
	if r.why == "" || len(r.kept) == 0 {
		return ""
	}
	if r.why == "gx.partial.why.guard" {
		return i18n.T("gx.revert-change.whole.guard", strings.Join(r.kept, ", "))
	}
	return i18n.T("gx.revert-change.whole", strings.Join(r.kept, ", "), whyText(r.why))
}

// logOut: where the plugin writes its log lines (stderr; the plugin client forwards them to the platform's log).
var logOut io.Writer = os.Stderr

// logPartial: one line about a partial revert that was asked for: what was done, or why the whole commit was
// reverted instead (the reason key and field paths only, never a value).
func logPartial(r partialResult, short string) {
	switch {
	case len(r.reverted) > 0:
		fmt.Fprintf(logOut, "gitops revert-change %s: partial revert; reverted=%s kept=%s\n", short, strings.Join(r.reverted, ","), strings.Join(r.kept, ","))
	case r.why != "":
		fmt.Fprintf(logOut, "gitops revert-change %s: whole revert instead of partial; reason=%s kept=%s\n", short, r.why, strings.Join(r.kept, ","))
	default:
		fmt.Fprintf(logOut, "gitops revert-change %s: whole revert; every change of the commit is inside the fix surface\n", short)
	}
}

// whyText: the reason of a fallback in the configured language (literal keys: the catalog check finds them).
func whyText(key string) string {
	switch key {
	case "gx.partial.why.apply":
		return i18n.T("gx.partial.why.apply")
	case "gx.partial.why.hunk":
		return i18n.T("gx.partial.why.hunk")
	case "gx.partial.why.mixed":
		return i18n.T("gx.partial.why.mixed")
	case "gx.partial.why.nodiff":
		return i18n.T("gx.partial.why.nodiff")
	case "gx.partial.why.nofix":
		return i18n.T("gx.partial.why.nofix")
	case "gx.partial.why.others":
		return i18n.T("gx.partial.why.others")
	case "gx.partial.why.paths":
		return i18n.T("gx.partial.why.paths")
	case "gx.partial.why.unsupported":
		return i18n.T("gx.partial.why.unsupported")
	case "gx.partial.why.verify":
		return i18n.T("gx.partial.why.verify")
	case "gx.partial.why.podspec":
		return i18n.T("gx.partial.why.podspec")
	}
	return key
}
