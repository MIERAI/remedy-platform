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
	"strings"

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
//   - in this environment it changes the target workload and no other rendered object;
//   - the revert applies cleanly and the environment then renders the workload exactly as before the commit.
//
// Otherwise refused: the report then tells a human which change to undo.
const OpRevertChange = "revert-change"

// remedyLineRe: a line the plugin wrote (its `# remedy` / `# remedy: <proposal>` marker), added by a commit.
var remedyLineRe = regexp.MustCompile(`(?m)^\+.*# remedy(:.*)?$`)

// maxChangeRevisions: how many commits of the application's directory are rendered at most.
const maxChangeRevisions = 30

func revertChange(workdir string, target contract.Target, c contract.FixSpec) ([]string, string, error) {
	for k := range c.Fields {
		if k != ProposalField && k != TrackField {
			return nil, "", refuse("revert-change 不接受字段 %s(平台从仓库历史里找要撤销的提交)", k)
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
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-C", workdir}, args...)...)
		cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
		var errb bytes.Buffer
		cmd.Stderr = &errb
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
		}
		return strings.TrimSpace(string(out)), nil
	}
	// render(rev): the environment's objects at a revision ("" = the working tree)
	render := func(rev string) ([]map[string]any, error) {
		if rev == "" {
			objs, _, err := renderEnv(workdir, loc)
			return objs, err
		}
		tmp, err := os.MkdirTemp("", "remedy-revert-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmp)
		cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "-C", workdir, "archive", "--format=tar", rev, "--", loc.app.Dir)
		arch, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("git archive %.12s: %v", rev, err)
		}
		x := exec.CommandContext(ctx, "tar", "-x", "-C", tmp)
		x.Stdin = bytes.NewReader(arch)
		if err := x.Run(); err != nil {
			return nil, err
		}
		objs, _, err := renderEnv(tmp, loc)
		return objs, err
	}
	now, err := render("")
	if err != nil {
		return nil, "", refuse("渲染现在的环境失败: %v", err)
	}
	cur := pick(now, loc)
	if cur == nil {
		return nil, "", refuse("渲染结果里没有 workload %s", target.Name)
	}
	out, err := git("log", "--format=%H", "-n", fmt.Sprint(maxChangeRevisions+1), "--", loc.app.Dir)
	if err != nil {
		return nil, "", refuse("读不到仓库历史(%v);请人撤销引入问题的提交", err)
	}
	commits := strings.Fields(out)
	culprit, newer := "", ""
	var before []map[string]any
	for _, h := range commits {
		objs, err := render(h)
		if err != nil {
			newer = h // that revision does not render: it cannot be compared, look further back
			continue
		}
		if o := pick(objs, loc); !reflect.DeepEqual(o, cur) {
			if newer == "" {
				return nil, "", refuse("工作区有没提交的改动(渲染和最新提交不一样);不撤销")
			}
			culprit, before = newer, objs
			break
		}
		newer = h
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
	if others := changedOthers(before, after, loc); len(others) > 0 {
		return nil, "", refuse("提交 %s 在这个环境里还改了 %s;不只是 %s 的改动, 请人撤销", short, strings.Join(others, ", "), loc.name)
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
	note, err := Validate(workdir, loc)
	if err != nil {
		return nil, "", err
	}
	subject, _ := git("log", "-1", "--format=%s", culprit)
	return changed, i18n.T("gx.revert-change", short, truncateRunes(subject, 80), loc.name, strings.Join(changed, ", ")) + note, nil
}

// changedOthers: the rendered objects other than the target workload that differ between two renders ("Kind/name").
func changedOthers(a, b []map[string]any, loc *location) []string {
	key := func(o map[string]any) string {
		k, _ := o["kind"].(string)
		md, _ := o["metadata"].(map[string]any)
		n, _ := md["name"].(string)
		return k + "/" + n
	}
	index := func(objs []map[string]any) map[string]map[string]any {
		m := map[string]map[string]any{}
		for _, o := range objs {
			m[key(o)] = o
		}
		return m
	}
	ia, ib := index(a), index(b)
	self := ""
	if t := pick(a, loc); t != nil {
		self = key(t)
	} else if t := pick(b, loc); t != nil {
		self = key(t)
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
