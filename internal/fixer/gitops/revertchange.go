package gitops

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// OpRevertChange: undo the repository change that introduced a configuration fault (internal/decide: a configuration
// cause whose origin is a gitops rollout). Only the platform proposes it, from its own facts; it carries no values.
// The plugin finds the change itself: the application directory's commits are rendered newest first; the newest
// commit after which the target workload renders differently from the revision before it is the change. It is
// reverted with `git revert --no-commit` (a faithful undo of that commit) only when:
//   - the commit touches files under the application's directory only, and is not a change the platform wrote
//     itself (a `# remedy:` line; a platform fix is undone by revert, from the regression watch);
//   - in this environment it changes the target workload and, besides it, only ConfigMaps the workload references
//     (never a Secret, nothing else);
//   - the revert applies cleanly and the environment then renders the workload (and those ConfigMaps) exactly as
//     before the commit.
//
// Otherwise refused: the report then tells a human which change to undo.
const OpRevertChange = "revert-change"

// remedyLineRe: a line the plugin wrote (its `# remedy` / `# remedy: <proposal>` marker), added by a commit.
var remedyLineRe = regexp.MustCompile(`(?m)^\+.*# remedy(:.*)?$`)

// maxChangeRevisions: how many commits of the application's directory are rendered at most.
const maxChangeRevisions = 30

// history: the application directory's git history in a working copy, rendered per revision.
type history struct {
	ctx     context.Context
	workdir string
	loc     *location
}

func (h history) git(args ...string) (string, error) {
	cmd := exec.CommandContext(h.ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-C", h.workdir}, args...)...)
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var errb bytes.Buffer
	cmd.Stderr = &errb
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// render: the environment's objects at a revision ("" = the working tree).
func (h history) render(rev string) ([]map[string]any, error) {
	if rev == "" {
		objs, _, err := renderEnv(h.workdir, h.loc)
		return objs, err
	}
	tmp, err := os.MkdirTemp("", "remedy-revert-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	cmd := exec.CommandContext(h.ctx, "git", "-c", "core.hooksPath=/dev/null", "-C", h.workdir, "archive", "--format=tar", rev, "--", h.loc.app.Dir)
	arch, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git archive %.12s: %v", rev, err)
	}
	x := exec.CommandContext(h.ctx, "tar", "-x", "-C", tmp)
	x.Stdin = bytes.NewReader(arch)
	if err := x.Run(); err != nil {
		return nil, err
	}
	objs, _, err := renderEnv(tmp, h.loc)
	return objs, err
}

// commits: the application directory's commits, newest first, with their commit times (at most n).
func (h history) commits(n int) ([]string, []time.Time, error) {
	out, err := h.git("log", "--format=%H %ct", "-n", fmt.Sprint(n), "--", h.loc.app.Dir)
	if err != nil {
		return nil, nil, err
	}
	var hs []string
	var ts []time.Time
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) != 2 {
			continue
		}
		sec, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			continue
		}
		hs, ts = append(hs, f[0]), append(ts, time.Unix(sec, 0).UTC())
	}
	return hs, ts, nil
}

// newestChange: walking commits newest first from cur (the target as rendered at the newest point), the newest commit
// after which the target renders differently from the revision before it, and the render before it. dirty: the very
// first commit already differs from cur (uncommitted changes in the working tree).
func (h history) newestChange(commits []string, cur map[string]any) (culprit string, before []map[string]any, dirty bool) {
	newer := ""
	for _, c := range commits {
		objs, err := h.render(c)
		if err != nil {
			newer = c // that revision does not render: it cannot be compared, look further back
			continue
		}
		if o := pick(objs, h.loc); !reflect.DeepEqual(o, cur) {
			if newer == "" {
				return "", nil, true
			}
			return newer, objs, false
		}
		newer = c
	}
	return "", nil, false
}

// RepoChange: the repository commit that last changed how a workload renders.
type RepoChange struct {
	Commit  string    // full hash
	Subject string    // first line of the message
	At      time.Time // commit time
	Files   []string  // files the commit changed
	// Paths: the fields of the workload that differ between the render before the commit and the render at it
	// (FieldPaths); empty when the commit's render could not be compared. Others: the other rendered objects the
	// commit changed in this environment ("Kind/name"); the workload alone is a single-workload change.
	Paths  []string
	Others []string // blocking: see blockingOthers
}

// RecentChange: the newest commit of the workload's application, committed at or before until, after which the
// workload renders differently from the revision before it (the change that could have brought a fault in before
// the symptom). ok false: none among the last commits before until. An error when the layout does not know the
// workload, a revision cannot be rendered at the start, or the history is shallow and shows no change.
func RecentChange(workdir, namespace, name string, until time.Time) (RepoChange, bool, error) {
	loc, err := resolve(workdir, namespace, name)
	if err != nil {
		return RepoChange{}, false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*renderTimeout)
	defer cancel()
	h := history{ctx: ctx, workdir: workdir, loc: loc}
	all, times, err := h.commits(4 * maxChangeRevisions)
	if err != nil {
		return RepoChange{}, false, err
	}
	var commits []string
	var at []time.Time
	for i, c := range all {
		if !times[i].After(until) && len(commits) <= maxChangeRevisions {
			commits, at = append(commits, c), append(at, times[i])
		}
	}
	if len(commits) == 0 {
		return RepoChange{}, false, nil
	}
	objs, err := h.render(commits[0])
	if err != nil {
		return RepoChange{}, false, err
	}
	cur := pick(objs, loc)
	if cur == nil {
		return RepoChange{}, false, refuse("渲染结果里没有 workload %s", name)
	}
	culprit, before, _ := h.newestChange(commits, cur)
	if culprit == "" {
		if sh, _ := h.git("rev-parse", "--is-shallow-repository"); sh == "true" {
			return RepoChange{}, false, refuse("浅克隆, 看不到以前的样子")
		}
		return RepoChange{}, false, nil
	}
	rc := RepoChange{Commit: culprit}
	for i, c := range commits {
		if c == culprit {
			rc.At = at[i]
		}
	}
	rc.Subject, _ = h.git("log", "-1", "--format=%s", culprit)
	if files, err := h.git("show", "--format=", "--name-only", culprit); err == nil {
		rc.Files = strings.Fields(files)
	}
	if after, err := h.render(culprit); err == nil {
		rc.Paths = FieldPaths(pick(before, loc), pick(after, loc))
		rc.Others = blockingOthers(before, after, loc)
	}
	return rc, true, nil
}

// upstreamKinds: the workload kinds fields.kind of a revert-change may name (action_policy.revert_upstream).
var upstreamKinds = map[string]bool{"Deployment": true, "StatefulSet": true, "DaemonSet": true}

func revertChange(workdir string, target contract.Target, c contract.FixSpec) ([]string, string, error) {
	for k := range c.Fields {
		if k != ProposalField && k != TrackField && k != SurfaceField && k != "kind" && k != "name" {
			return nil, "", refuse("revert-change 不接受字段 %s(平台从仓库历史里找要撤销的提交)", k)
		}
	}
	// fields kind / name (an upstream workload's commit, action_policy.revert_upstream): only together, a workload kind,
	// and naming the target this call was handed (the proposal's target, already redirected to it) — never another one
	kind, hasKind := c.Fields["kind"]
	name, hasName := c.Fields["name"]
	if hasKind || hasName {
		k, _ := kind.(string)
		n, _ := name.(string)
		if !upstreamKinds[k] || n == "" || n != target.Name {
			return nil, "", refuse("revert-change 的 fields.kind / name(%v / %v)必须一起给, 是 Deployment / StatefulSet / DaemonSet, 并且就是这次的目标 %s", kind, name, target.Name)
		}
	}
	if c.Value != nil || c.Path != "" {
		return nil, "", refuse("revert-change 不接受 path / value")
	}
	loc, err := resolve(workdir, target.Namespace, target.Name)
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*renderTimeout)
	defer cancel()
	h := history{ctx: ctx, workdir: workdir, loc: loc}
	git, render := h.git, h.render
	now, err := render("")
	if err != nil {
		return nil, "", refuse("渲染现在的环境失败: %v", err)
	}
	cur := pick(now, loc)
	if cur == nil {
		return nil, "", refuse("渲染结果里没有 workload %s", target.Name)
	}
	if k, _ := kind.(string); hasKind && cur["kind"] != k {
		return nil, "", refuse("渲染结果里的 %s 是 %v, 不是 fields.kind %s", target.Name, cur["kind"], k)
	}
	commits, _, err := h.commits(maxChangeRevisions + 1)
	if err != nil {
		return nil, "", refuse("读不到仓库历史(%v);请人撤销引入问题的提交", err)
	}
	culprit, before, dirty := h.newestChange(commits, cur)
	if dirty {
		return nil, "", refuse("工作区有没提交的改动(渲染和最新提交不一样);不撤销")
	}
	if culprit == "" {
		if sh, _ := git("rev-parse", "--is-shallow-repository"); sh == "true" {
			return nil, "", refuse("浅克隆, 看不到以前的样子;请人撤销")
		}
		return nil, "", refuse("最近 %d 个提交里 %s 渲染出来一直是现在的样子;没有可撤销的改动", len(commits), loc.name)
	}
	short := culprit[:12]
	files, err := git("show", "--format=", "--name-only", culprit)
	if err != nil {
		return nil, "", refuse("读不到提交 %s 改了哪些文件: %v", short, err)
	}
	for _, f := range strings.Fields(files) {
		if !strings.HasPrefix(f, strings.TrimSuffix(loc.app.Dir, "/")+"/") {
			return nil, "", refuse("提交 %s 还改了应用目录以外的文件 %s;整体撤销会动到别的东西, 请人撤销", short, f)
		}
	}
	if diff, err := git("show", "--format=", culprit); err == nil && remedyLineRe.MatchString(diff) {
		return nil, "", refuse("提交 %s 是平台自己写的修法;撤销修法走回退检测(revert), 不在这里", short)
	}
	after, err := render(culprit)
	if err != nil {
		return nil, "", refuse("渲染提交 %s 失败: %v", short, err)
	}
	// besides the workload, only ConfigMaps the workload references (before or after the commit) may change with it;
	// a Secret never (its values are not reviewed in a PR diff), anything else neither
	refs := configMapRefs(pick(before, loc), pick(after, loc))
	others := changedOthers(before, after, loc)
	var cms, secrets, rest []string
	for _, o := range others {
		kind, name, _ := strings.Cut(o, "/")
		switch {
		case kind == "Secret":
			secrets = append(secrets, o)
		case kind == "ConfigMap" && refs[name]:
			cms = append(cms, o)
		default:
			rest = append(rest, o)
		}
	}
	if len(secrets) > 0 {
		return nil, "", refuse("提交 %s 在这个环境里还改了 %s;Secret 不自动撤销, 请人撤销", short, strings.Join(secrets, ", "))
	}
	if len(rest) > 0 {
		return nil, "", refuse("提交 %s 在这个环境里还改了 %s;不只是 %s 和它引用的 ConfigMap 的改动, 请人撤销", short, strings.Join(rest, ", "), loc.name)
	}
	// partial revert (switched on by the platform sending the fix surface): undo only the hunks inside the surface;
	// when the changes cannot be told apart reliably the whole commit is reverted below, as without the switch
	var wholeSuffix string
	if surface := partialSurface(c.Fields); len(surface) > 0 {
		pr := h.partialRevert(culprit, before, after, surface, cms)
		logPartial(pr, short)
		if len(pr.reverted) > 0 {
			names, err := git("diff", "--cached", "--name-only")
			if err != nil {
				return nil, "", err
			}
			changed := strings.Fields(names)
			sort.Strings(changed)
			note, err := Validate(workdir, loc)
			if err != nil {
				return nil, "", err
			}
			subject, _ := git("log", "-1", "--format=%s", culprit)
			return changed, partialSummary(pr, short, truncateRunes(subject, 80), loc.name, changed) + note, nil
		}
		wholeSuffix = wholeNote(pr)
	}
	if _, err := git("revert", "--no-commit", "--no-edit", culprit); err != nil {
		_, _ = git("revert", "--abort")
		return nil, "", refuse("撤销提交 %s 有冲突(之后又有人改过这些行);请人撤销: %v", short, err)
	}
	names, err := git("diff", "--cached", "--name-only")
	if err != nil {
		return nil, "", err
	}
	changed := strings.Fields(names)
	if len(changed) == 0 {
		return nil, "", refuse("撤销提交 %s 没有改动;没有要改的", short)
	}
	sort.Strings(changed)
	reverted, err := render("")
	if err != nil {
		return nil, "", refuse("撤销之后渲染失败: %v", err)
	}
	if !reflect.DeepEqual(pick(reverted, loc), pick(before, loc)) {
		return nil, "", refuse("撤销提交 %s 之后 %s 没有回到那次提交之前的样子(之后还有别的改动);请人撤销", short, loc.name)
	}
	ib, ir := indexObjects(before), indexObjects(reverted)
	for _, k := range cms {
		if !reflect.DeepEqual(ib[k], ir[k]) {
			return nil, "", refuse("撤销提交 %s 之后 %s 没有回到那次提交之前的样子(之后还有别的改动);请人撤销", short, k)
		}
	}
	note, err := Validate(workdir, loc)
	if err != nil {
		return nil, "", err
	}
	subject, _ := git("log", "-1", "--format=%s", culprit)
	return changed, i18n.T("gx.revert-change", short, truncateRunes(subject, 80), loc.name, strings.Join(changed, ", ")) + wholeSuffix + note, nil
}

// configMapRefs: the ConfigMaps a workload object references (env valueFrom, envFrom, volumes, projected volumes),
// over all given renders of it.
func configMapRefs(objs ...map[string]any) map[string]bool {
	out := map[string]bool{}
	var walk func(v any, parent string)
	walk = func(v any, parent string) {
		switch x := v.(type) {
		case map[string]any:
			if parent == "configMapKeyRef" || parent == "configMapRef" || parent == "configMap" {
				if n, ok := x["name"].(string); ok && n != "" {
					out[n] = true
				}
			}
			for k, c := range x {
				walk(c, k)
			}
		case []any:
			for _, c := range x {
				walk(c, parent)
			}
		}
	}
	for _, o := range objs {
		if o != nil {
			walk(o["spec"], "spec")
		}
	}
	return out
}

func objectKey(o map[string]any) string {
	k, _ := o["kind"].(string)
	md, _ := o["metadata"].(map[string]any)
	n, _ := md["name"].(string)
	return k + "/" + n
}

func indexObjects(objs []map[string]any) map[string]map[string]any {
	m := map[string]map[string]any{}
	for _, o := range objs {
		m[objectKey(o)] = o
	}
	return m
}

// blockingOthers: the objects the commit changed besides the workload that make it more than the workload's own change:
// everything except the ConfigMaps the workload references (revert-change takes those along). Empty = a clean
// single-workload change (what revert-change can undo).
func blockingOthers(before, after []map[string]any, loc *location) []string {
	refs := configMapRefs(pick(before, loc), pick(after, loc))
	var out []string
	for _, o := range changedOthers(before, after, loc) {
		kind, name, _ := strings.Cut(o, "/")
		if kind == "ConfigMap" && refs[name] {
			continue
		}
		out = append(out, o)
	}
	return out
}

// changedOthers: the rendered objects other than the target workload that differ between two renders ("Kind/name").
func changedOthers(a, b []map[string]any, loc *location) []string {
	ia, ib := indexObjects(a), indexObjects(b)
	self := ""
	if t := pick(a, loc); t != nil {
		self = objectKey(t)
	} else if t := pick(b, loc); t != nil {
		self = objectKey(t)
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range []map[string]map[string]any{ia, ib} {
		for k := range m {
			if k == self || seen[k] {
				continue
			}
			seen[k] = true
			if !reflect.DeepEqual(ia[k], ib[k]) {
				out = append(out, k)
			}
		}
	}
	sort.Strings(out)
	return out
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
