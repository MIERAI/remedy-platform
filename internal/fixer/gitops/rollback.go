package gitops

// Rollback (a mitigation, design §6.7): set the workload's image tag in ONE environment back to the
// version that environment ran before. Where the tag lives:
//
//   - kustomize: the overlay's `images:` entry whose name is the container's image (base image without
//     tag); its newTag. No entry in this overlay → refused (the tag is set in the base or elsewhere,
//     which other environments share).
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
	if get(entry, "digest") != nil {
		return nil, refuse("%s 的 %s 用 digest 固定版本;回滚需要人改", kustRel, repo)
	}
	cur := str(entry, "newTag")
	extract := func(b []byte) string {
		var d yaml.Node
		if yaml.Unmarshal(b, &d) != nil || len(d.Content) == 0 {
			return ""
		}
		return str(lookup(d.Content[0], []seg{{key: "images", name: repo}}), "newTag")
	}
	from, to, source, err := w.versions(kustRel, cur, extract)
	if err != nil {
		return nil, err
	}
	if err := p.fileOK(kustRel); err != nil {
		return nil, err
	}
	if _, _, err := kd.set([]seg{{key: "images", name: repo}, {key: "newTag"}}, quoteTag(to), p.note()); err != nil {
		return nil, err
	}
	if err := kd.save(); err != nil {
		return nil, err
	}
	return &rollbackResult{result: result{files: []string{kustRel}, where: kustRel}, container: c, image: repo, from: from, to: to, source: source}, nil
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
	from, to, source, err := w.versions(l.valuesFile, cur, extract)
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
func (w *rollbackWriter) versions(file, cur string, extract func([]byte) string) (from, to, source string, err error) {
	p := w.plan
	if cur == "" {
		return "", "", "", refuse("%s 里没有当前的镜像 tag", file)
	}
	if p.from != "" && p.from != cur {
		return "", "", "", refuse("平台记录的出问题的版本是 %s,但 %s 里现在是 %s:可能已经有人改过,不回滚", p.from, file, cur)
	}
	prev, err := History(w.root, file, cur, extract)
	if err != nil {
		return "", "", "", err
	}
	switch {
	case prev.Value != "" && p.to != "" && prev.Value != p.to:
		// the platform picked an older revision (the last one that ran healthy; several releases in a row): fine
		// when this environment ran it before according to the repository too
		if at, by, ok := HistoryHas(w.root, file, p.to, extract); ok {
			return cur, p.to, fmt.Sprintf("%s 取自平台的上线记录(最后一个持续健康的版本; 仓库历史里紧挨着的上一个版本 %s 不健康);仓库历史里这个环境 %s(提交 %s)用过它",
				p.to, prev.Value, at.UTC().Format("2006-01-02 15:04 UTC"), short(by)), nil
		}
		return "", "", "", refuse("仓库历史里 %s 之前的版本是 %s,平台的上线记录说上一个版本是 %s(仓库历史里没有用过);对不上,需要人判断", cur, prev.Value, p.to)
	case prev.Value != "":
		src := fmt.Sprintf("%s 是 %s(提交 %s)把版本改成 %s 之前这个环境用的版本(取自 %s 的 git 历史)",
			prev.Value, prev.ChangedAt.UTC().Format("2006-01-02 15:04 UTC"), short(prev.ChangedBy), cur, file)
		if p.to != "" {
			src += ",和平台的上线记录一致"
		}
		return cur, prev.Value, src, nil
	case p.to != "":
		return cur, p.to, fmt.Sprintf("%s 取自平台的上线记录(Prometheus 看到的上一个运行版本);%s 的 git 历史不可用(%s)", p.to, file, prev.Why), nil
	}
	return "", "", "", refuse("判断不了上一个版本:%s;平台也没有上线记录。不回滚", prev.Why)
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
		what += " 容器 " + r.container
	}
	return fmt.Sprintf("%s 的 %s 环境: %s: 镜像 %s 回滚 %s → %s(%s;写在 %s;只改这个环境,base 和其他环境不变)",
		loc.app.Dir, loc.env, what, r.image, r.from, r.to, r.source, r.where)
}
