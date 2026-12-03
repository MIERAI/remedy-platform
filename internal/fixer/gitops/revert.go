package gitops

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// OpRevert (design §6.3「合并后的回退检测」): undo a fix the platform merged earlier, because the namespace got worse
// after it went live. Only the platform proposes it (never a model): fields.revert = the proposal id of that fix.
// The commit is found by the marker every line the plugin writes carries (`# remedy: <proposal id>`), in the
// checkout's own history, and reverted with `git revert --no-commit` — a faithful undo of exactly that change,
// whatever it touched. No history (a shallow clone), several candidate commits, a conflict, or the marker no longer
// in the tree → refused: the PR body then tells the reviewer which PR to revert by hand.
const OpRevert = "revert"

// RevertField: the FixSpec field naming the proposal to revert.
const RevertField = "revert"

var proposalIDRe = regexp.MustCompile(`^[A-Za-z0-9_.:/@-]{1,200}$`)

func revert(workdir string, target contract.Target, c contract.FixSpec) ([]string, string, error) {
	id, _ := c.Fields[RevertField].(string)
	if !proposalIDRe.MatchString(id) {
		return nil, "", refuse("revert 需要 fields.revert = 要撤销的提案 id(got %q)", id)
	}
	for k := range c.Fields {
		if k != RevertField && k != ProposalField && k != TrackField {
			return nil, "", refuse("revert 不接受字段 %s", k)
		}
	}
	if c.Value != nil || c.Path != "" {
		return nil, "", refuse("revert 不接受 path / value")
	}
	marker := "remedy: " + id
	ctx, cancel := context.WithTimeout(context.Background(), renderTimeout)
	defer cancel()
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Dir = workdir
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(stderr.String()))
		}
		return strings.TrimSpace(string(out)), nil
	}
	if grep, _ := git("grep", "-l", "-F", marker); grep == "" {
		return nil, "", refuse("仓库里已经没有 %q 标记的行(已经撤销或被改过);需要人确认", marker)
	}
	shas, err := git("log", "--format=%H", "-S", marker)
	if err != nil {
		return nil, "", refuse("读不到仓库历史(%v);请人撤销那个修法的 PR", err)
	}
	cands := strings.Fields(shas)
	switch len(cands) {
	case 0:
		return nil, "", refuse("仓库历史里找不到加上 %q 的提交(浅克隆?);请人撤销那个修法的 PR", marker)
	case 1:
	default:
		return nil, "", ambiguous("%d 个提交改过 %q 标记的行;请人撤销", len(cands), marker)
	}
	if _, err := git("revert", "--no-commit", "--no-edit", cands[0]); err != nil {
		_, _ = git("revert", "--abort")
		return nil, "", refuse("撤销提交 %.12s 有冲突(之后又有人改过这些行);请人撤销: %v", cands[0], err)
	}
	names, err := git("diff", "--cached", "--name-only")
	if err != nil {
		return nil, "", err
	}
	files := strings.Fields(names)
	if len(files) == 0 {
		return nil, "", refuse("撤销提交 %.12s 没有改动;没有要改的", cands[0])
	}
	sort.Strings(files)
	note := ""
	if loc, err := resolve(workdir, target.Namespace, target.Name); err == nil { // dry-run: the environment still renders
		if note, err = Validate(workdir, loc); err != nil {
			return nil, "", err
		}
	}
	return files, i18n.T("gx.revert", id, cands[0][:12], strings.Join(files, ", ")) + note, nil
}
