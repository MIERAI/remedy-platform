package gitops

// Rollback (a mitigation, design §6.7): set the workload's image in ONE environment back to the reference that
// environment ran before — the whole reference: repository, tag and digest (2026-12-03: a bad release that also
// changed the repository kept the wrong repository when only the tag went back; found via the ITBench benchmark).
// Where it lives:
//
//   - kustomize: the overlay's `images:` entry whose name is the container's image (base image without
//     tag); its newName / newTag / digest. No entry in this overlay → refused (the version is set in the base or
//     elsewhere, which other environments share).
//   - Helm: the values key the template's `image:` line reads for the tag (…tag), in values-<env>.yaml.
//
// "Previous" comes from the gitops repository's own history of that file (git log of the checkout):
// the newest earlier value that differs from the current one. The platform's record (fields to / from,
// from the recent-change context: what Prometheus saw running) cross-checks it: from must be what the
// file says now (otherwise someone already changed it: refused), to must equal the history's previous
// value. Without history (a shallow clone), to alone is used and the summary says so. Neither → refused.

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/i18n"
	"gopkg.in/yaml.v3"
)

type rollbackWriter struct {
	root string
	loc  *location
	plan *plan
}

// rollbackResult: result plus what the summary needs.
type rollbackResult struct {
	result
	container, image string
	from, to         string
	source           string // where "previous" came from (Chinese)
}

func (w *rollbackWriter) write() (*rollbackResult, error) {
	if w.loc.overlay != "" {
		return w.kustomize()
	}
	return w.helm()
}

// imageRepo: an image reference without tag / digest.
func imageRepo(image string) string {
	if i := strings.Index(image, "@"); i >= 0 {
		image = image[:i]
	}
	slash := strings.LastIndex(image, "/")
	if i := strings.LastIndex(image, ":"); i > slash {
		image = image[:i]
	}
	return image
}

func (w *rollbackWriter) kustomize() (*rollbackResult, error) {
	l, p := w.loc, w.plan
	names, byName := containers(l.base)
	c, err := pickContainer(p.container, l.container, names, l.kind+"/"+l.name+"("+l.baseFile+")")
	if err != nil {
		return nil, err
	}
	l.container = c
	img, _ := byName[c]["image"].(string)
	repo := imageRepo(img)
	if repo == "" {
		return nil, refuse("%s/%s 容器 %s 没有 image", l.kind, l.name, c)
	}
	kustRel := kustomizationFile(w.root, l.overlay)
	kd, err := loadDoc(filepath.Join(w.root, kustRel))
	if err != nil {
		return nil, err
	}
	entry := lookup(kd.root, []seg{{key: "images", name: repo}})
	if entry == nil {
		return nil, refuse("%s 没有镜像 %s 的 images 项;版本写在 base 或别处(其他环境共用),不回滚", kustRel, repo)
	}
	refOf := func(e *yaml.Node) string {
		return imageRef{str(e, "newName"), str(e, "newTag"), str(e, "digest")}.String()
	}
	cur := refOf(entry)
	extract := func(b []byte) string {
		var d yaml.Node
		if yaml.Unmarshal(b, &d) != nil || len(d.Content) == 0 {
			return ""
		}
		e := lookup(d.Content[0], []seg{{key: "images", name: repo}})
		if e == nil {
			return ""
		}
		return refOf(e)
	}
	fromRef, toRef, source, record, err := w.versions(kustRel, cur, extract)
	if err != nil {
		return nil, err
	}
	if err := p.fileOK(kustRel); err != nil {
		return nil, err
	}
	was, back := parseRef(fromRef), parseRef(toRef)
	if record { // the platform's record knows the tag only: the rest stays
		back.name, back.digest = was.name, was.digest
	}
	if back.digest == "" && was.digest != "" {
		return nil, refuse("%s 的 %s 现在用 digest 固定, 之前的版本没有 digest: 回滚需要人改", kustRel, repo)
	}
	set := func(key, val string) error {
		_, _, err := kd.set([]seg{{key: "images", name: repo}, {key: key}}, val, p.note())
		return err
	}
	if back.name != was.name { // the release changed the repository too: put it back (no newName before = the base's)
		name := back.name
		if name == "" {
			name = repo
		}
		if err := set("newName", name); err != nil {
			return nil, err
		}
	}
	if back.tag != "" && back.tag != was.tag {
		if err := set("newTag", quoteTag(back.tag)); err != nil {
			return nil, err
		}
	}
	if back.digest != "" && back.digest != was.digest {
		if err := set("digest", back.digest); err != nil {
			return nil, err
		}
	}
	from, to := was.display(repo), back.display(repo)
	if err := kd.save(); err != nil {
		return nil, err
	}
	return &rollbackResult{result: result{files: []string{kustRel}, where: kustRel}, container: c, image: repo, from: from, to: to, source: source}, nil
}

// imageRef: a kustomize images entry's version: newName, newTag, digest (each may be empty).
type imageRef struct{ name, tag, digest string }

// String: the comparable form — the tag alone when only the tag is set, else name|tag|digest.
func (r imageRef) String() string {
	if r.name == "" && r.digest == "" {
		return r.tag
	}
	return r.name + "|" + r.tag + "|" + r.digest
}

func parseRef(s string) imageRef {
	if !strings.Contains(s, "|") {
		return imageRef{tag: s}
	}
	p := strings.SplitN(s, "|", 3)
	return imageRef{p[0], p[1], p[2]}
}

// display: repo:tag / repo@digest for the summary; the tag alone when the repository is the base's.
func (r imageRef) display(base string) string {
	out := r.tag
	if r.digest != "" {
		out = "@" + r.digest
	}
	if r.name != "" && r.name != base {
		if r.digest == "" {
			out = ":" + out
		}
		out = r.name + out
	}
	return out
}

var tagKeyRe = regexp.MustCompile(`(?i)(^|\.)tag$`)

func (w *rollbackWriter) helm() (*rollbackResult, error) {
	l, p := w.loc, w.plan
	hw := &helmWriter{root: w.root, loc: l, plan: p}
	ts, err := hw.templates()
	if err != nil {
		return nil, err
	}
	var t *helmTemplate
	for i := range ts {
		if ts[i].name == l.name && (l.kind == "" || l.kind == ts[i].kind) {
			if t != nil {
				return nil, ambiguous("%s 的模板里有多个 workload 叫 %s", l.chart, l.name)
			}
			t = &ts[i]
		}
	}
	if t == nil {
		return nil, refuse("%s 的模板里找不到 workload %s", l.chart, l.name)
	}
	if len(t.containers) != 1 {
		return nil, refuse("%s 有 %d 个容器;values 的镜像键分不出是哪个容器的,需要人改", t.file, len(t.containers))
	}
	l.kind, l.template = t.kind, t.file
	if t.containers[0] != "" {
		l.container = t.containers[0]
	}
	var keys []string
	for _, k := range imageValuesKeys(t.lines) {
		if tagKeyRe.MatchString(k) {
			keys = append(keys, k)
		}
	}
	if len(keys) != 1 {
		return nil, refuse("%s 的 image 行没有读一个 values 的 tag 键(找到 %d 个);回滚需要人改", t.file, len(keys))
	}
	key := strings.Split(keys[0], ".")
	vd, err := loadDoc(filepath.Join(w.root, l.valuesFile))
	if err != nil {
		return nil, err
	}
	cur := getPath(toAny(vd.root), key...)
	if cur == "" {
		return nil, refuse("%s 没有设置 %s(版本来自 chart 的默认值,所有环境共用);不回滚", l.valuesFile, keys[0])
	}
	extract := func(b []byte) string {
		var m any
		if yaml.Unmarshal(b, &m) != nil {
			return ""
		}
		return getPath(m, key...)
	}
	from, to, source, _, err := w.versions(l.valuesFile, cur, extract)
	if err != nil {
		return nil, err
	}
	if err := p.fileOK(l.valuesFile); err != nil {
		return nil, err
	}
	var sg []seg
	for _, k := range key {
		sg = append(sg, seg{key: k})
	}
	if _, _, err := vd.set(sg, quoteTag(to), p.note()); err != nil {
		return nil, err
	}
	if err := vd.save(); err != nil {
		return nil, err
	}
	repo := getPath(toAny(vd.root), append(key[:len(key)-1:len(key)-1], "repository")...)
	if repo == "" {
		repo = keys[0]
	}
	return &rollbackResult{result: result{files: []string{l.valuesFile}, where: l.valuesFile}, container: l.container, image: repo, from: from, to: to, source: source}, nil
}

var imageLineRe = regexp.MustCompile(`^\s*(- )?image:\s*(.*)$`)

// imageValuesKeys: every .Values key the template's image: lines read (repository, tag, ...).
func imageValuesKeys(lines []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range lines {
		m := imageLineRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		for _, v := range valuesRef.FindAllStringSubmatch(m[2], -1) {
			if !seen[v[1]] {
				seen[v[1]] = true
				out = append(out, v[1])
			}
		}
	}
	return out
}

func quoteTag(t string) string { return `"` + t + `"` }

// versions: the current tag (must be from, when given) and the one to go back to, with where the
// latter came from.
// record: "to" came from the platform's record (a tag), not from the repository's history.
func (w *rollbackWriter) versions(file, cur string, extract func([]byte) string) (from, to, source string, record bool, err error) {
	p := w.plan
	if cur == "" {
		return "", "", "", false, refuse("%s 里没有当前的镜像 tag", file)
	}
	tagOf := func(v string) string { return parseRef(v).tag }
	if p.from != "" && p.from != tagOf(cur) {
		return "", "", "", false, refuse("平台记录的出问题的版本是 %s,但 %s 里现在是 %s:可能已经有人改过,不回滚", p.from, file, cur)
	}
	prev, err := History(w.root, file, cur, extract)
	if err != nil {
		return "", "", "", false, err
	}
	switch {
	case prev.Value != "" && p.to != "" && tagOf(prev.Value) != p.to:
		// the platform picked an older revision (the last one that ran healthy; several releases in a row): fine
		// when this environment ran it before according to the repository too
		if at, by, ok := HistoryHas(w.root, file, p.to, func(b []byte) string { return tagOf(extract(b)) }); ok {
			return cur, p.to, i18n.T("gx.rb.from-record",
				p.to, prev.Value, at.UTC().Format("2006-01-02 15:04 UTC"), short(by)), true, nil
		}
		return "", "", "", false, refuse(i18n.T("gx.rb.mismatch"), cur, prev.Value, p.to)
	case prev.Value != "":
		src := i18n.T("gx.rb.from-git",
			prev.Value, prev.ChangedAt.UTC().Format("2006-01-02 15:04 UTC"), short(prev.ChangedBy), cur, file)
		if p.to != "" {
			src += i18n.T("gx.rb.agrees")
		}
		return cur, prev.Value, src, false, nil
	case p.to != "":
		return cur, p.to, i18n.T("gx.rb.from-prom", p.to, file, prev.Why), true, nil
	}
	return "", "", "", false, refuse(i18n.T("gx.rb.unknown"), prev.Why)
}

func short(h string) string {
	if len(h) > 7 {
		return h[:7]
	}
	return h
}

// Previous: what History found.
type Previous struct {
	Value     string    // the previous value ("" = unknown)
	ChangedBy string    // the commit that changed Value to the current value
	ChangedAt time.Time // its commit time
	Why       string    // why unknown
}

// History walks the git history of file (relative) in the checkout at root, newest first, and returns
// the newest earlier value (extract) that differs from current. Read-only git commands.
func History(root, file, current string, extract func([]byte) string) (Previous, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-C", root}, args...)...)
		cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
		}
		return out.Bytes(), nil
	}
	if _, err := git("rev-parse", "--verify", "HEAD"); err != nil {
		return Previous{Why: "工作目录不是 git 仓库"}, nil
	}
	file = path.Clean(filepath.ToSlash(file))
	out, err := git("log", "--format=%H %ct", "-n", "200", "--", file)
	if err != nil {
		return Previous{}, err
	}
	var newer string // the newest commit seen so far that still has the current value
	var newerAt time.Time
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	for _, ln := range lines {
		h, ts, ok := strings.Cut(ln, " ")
		if !ok {
			continue
		}
		var sec int64
		_, _ = fmt.Sscan(ts, &sec) // a bad timestamp reads as 0 (the epoch): never "recent"
		b, err := git("show", h+":"+file)
		if err != nil {
			continue // the file did not exist in that commit
		}
		v := extract(b)
		if v == current || v == "" {
			if v == current {
				newer, newerAt = h, time.Unix(sec, 0)
			}
			continue
		}
		if newer == "" {
			return Previous{Why: "历史里最新的值不是当前值"}, nil
		}
		return Previous{Value: v, ChangedBy: newer, ChangedAt: newerAt}, nil
	}
	if sh, _ := git("rev-parse", "--is-shallow-repository"); strings.TrimSpace(string(sh)) == "true" {
		return Previous{Why: "浅克隆, 只有最近的提交"}, nil
	}
	return Previous{Why: fmt.Sprintf("%d 个提交里这个值一直是 %s", len(lines), current)}, nil
}

// HistoryHas: whether the file (relative) held value in some commit of the checkout at root, and the newest such
// commit. Read-only git commands.
func HistoryHas(root, file, value string, extract func([]byte) string) (time.Time, string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-C", root}, args...)...)
		cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
		return cmd.Output()
	}
	file = path.Clean(filepath.ToSlash(file))
	out, err := git("log", "--format=%H %ct", "-n", "200", "--", file)
	if err != nil {
		return time.Time{}, "", false
	}
	for _, ln := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		h, ts, ok := strings.Cut(ln, " ")
		if !ok {
			continue
		}
		b, err := git("show", h+":"+file)
		if err != nil {
			continue
		}
		if extract(b) == value {
			var sec int64
			_, _ = fmt.Sscan(ts, &sec) // a bad timestamp reads as 0 (the epoch): never "recent"
			return time.Unix(sec, 0), h, true
		}
	}
	return time.Time{}, "", false
}

func rollbackSummary(loc *location, r *rollbackResult) string {
	what := loc.kind + "/" + loc.name
	if r.container != "" {
		what += i18n.T("gx.container", r.container)
	}
	return i18n.T("gx.rb.summary",
		loc.app.Dir, loc.env, what, r.image, r.from, r.to, r.source, r.where)
}
