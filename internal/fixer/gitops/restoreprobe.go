package gitops

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// OpRestoreProbe (design §6.8): put one probe of a container back to the last revision of the environment where it was
// different — the probe the environment rendered before the change that broke it. set-probe can only change a path,
// a port or a timing the model names; a release that rewrote the probe is undone more reliably by restoring it. The
// previous spec comes from the repository's own history: each earlier commit of the application's directory is
// rendered (kustomize / helm, as the fix's dry-run), newest first, until the container's probe differs from today's.
// It is then written as a set-probe of this environment only (path, port, timings; the same ranges and checks). A
// previous revision without that probe (the release added it) or with a non-httpGet probe is refused: removing or
// reshaping a probe is a human change. Without history (a shallow clone) → refused.
const OpRestoreProbe = "restore-probe"

// maxProbeRevisions: how many earlier commits are rendered at most.
const maxProbeRevisions = 30

func restoreProbe(workdir string, target contract.Target, c contract.FixSpec) ([]string, string, error) {
	kind, _ := fieldString(c.Fields, "probe")
	key := probeKinds[kind]
	if key == "" {
		return nil, "", refuse("restore-probe 需要 fields.probe = liveness / readiness / startup(got %q)", kind)
	}
	for k := range c.Fields {
		if k != "probe" && k != "container" && k != ProposalField && k != TrackField {
			return nil, "", refuse("restore-probe 不接受字段 %s", k)
		}
	}
	if c.Value != nil || c.Path != "" {
		return nil, "", refuse("restore-probe 不接受 path / value")
	}
	loc, err := resolve(workdir, target.Namespace, target.Name)
	if err != nil {
		return nil, "", err
	}
	probeOf := func(root string) (map[string]any, string, bool, error) {
		objs, _, err := renderEnv(root, loc)
		if err != nil {
			return nil, "", false, err
		}
		o := pick(objs, loc)
		if o == nil {
			return nil, "", false, nil
		}
		names, byName := containers(o)
		want, _ := fieldString(c.Fields, "container")
		cn, err := pickContainer(want, loc.container, names, loc.kind+"/"+loc.name)
		if err != nil {
			return nil, "", false, err
		}
		p, _ := byName[cn][key].(map[string]any)
		return p, cn, true, nil
	}
	cur, container, found, err := probeOf(workdir)
	if err != nil {
		return nil, "", refuse("渲染现在的环境失败: %v", err)
	}
	if !found {
		return nil, "", refuse("渲染结果里没有 workload %s", target.Name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*renderTimeout)
	defer cancel()
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-C", workdir}, args...)...)
		cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
		var errb bytes.Buffer
		cmd.Stderr = &errb
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
		}
		return out, nil
	}
	out, err := git("log", "--format=%H", "-n", fmt.Sprint(maxProbeRevisions+1), "--", loc.app.Dir)
	if err != nil {
		return nil, "", refuse("读不到仓库历史(%v);请人恢复探针", err)
	}
	commits := strings.Fields(string(out))
	var prev map[string]any
	var at string
	for _, h := range commits {
		tmp, err := os.MkdirTemp("", "remedy-probe-")
		if err != nil {
			return nil, "", err
		}
		arch, err := git("archive", "--format=tar", h, "--", loc.app.Dir)
		if err == nil {
			x := exec.CommandContext(ctx, "tar", "-x", "-C", tmp)
			x.Stdin = bytes.NewReader(arch)
			err = x.Run()
		}
		var p map[string]any
		var ok bool
		if err == nil {
			p, _, ok, err = probeOf(tmp)
		}
		_ = os.RemoveAll(tmp)
		if err != nil || !ok {
			continue // that revision does not render / has no such workload: older history says nothing about it
		}
		if !reflect.DeepEqual(p, cur) {
			prev, at = p, h
			if p == nil {
				return nil, "", refuse("提交 %.12s 之前的版本没有这个%s探针(是那次改动加上的): 删除探针需要人改", h, kind)
			}
			break
		}
	}
	if at == "" {
		if sh, _ := git("rev-parse", "--is-shallow-repository"); strings.TrimSpace(string(sh)) == "true" {
			return nil, "", refuse("浅克隆, 看不到探针以前的样子;请人恢复")
		}
		return nil, "", refuse("最近 %d 个提交里这个%s探针一直是现在的样子;没有可恢复的版本", len(commits), kind)
	}
	hg, _ := prev["httpGet"].(map[string]any)
	if hg == nil {
		return nil, "", refuse("之前的%s探针不是 httpGet(%v);请人恢复", kind, keys(prev))
	}
	fields := map[string]any{"probe": kind, "container": container}
	if id, ok := c.Fields[ProposalField]; ok {
		fields[ProposalField] = id
	}
	if p, ok := hg["path"]; ok {
		fields["path"] = fmt.Sprint(p)
	}
	if p, ok := hg["port"]; ok {
		fields["port"] = p
	}
	// timings: the previous value, or — when only the current probe sets it — the Kubernetes default (an overlay patch
	// cannot delete a field the shared base sets)
	k8sDefault := map[string]int{"initialDelaySeconds": 0, "periodSeconds": 10, "timeoutSeconds": 1, "failureThreshold": 3}
	for _, pi := range probeInts {
		if v, ok := prev[pi.k8s]; ok {
			if n, ok := intOf(v); ok {
				fields[pi.field] = float64(n)
			}
		} else if _, now := cur[pi.k8s]; now {
			if d := k8sDefault[pi.k8s]; d >= pi.min {
				fields[pi.field] = float64(d)
			}
		}
	}
	files, sum, err := Apply(workdir, target, contract.FixSpec{Plugin: "gitops", Op: OpSetProbe, File: c.File, Fields: fields})
	if err != nil {
		return nil, "", err
	}
	return files, i18n.T("gx.restore-probe", kind, at[:12]) + sum, nil
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func intOf(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), x == float64(int(x))
	}
	return 0, false
}
