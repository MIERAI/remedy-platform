package gitops

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// OpRestoreScheduling (design §6.8): put the pod's scheduling constraints — nodeSelector, affinity, tolerations — back to
// the last revision of the environment where they were different (rendering the repository's history like
// restore-config). For pods the scheduler cannot place after a release changed exactly those constraints; the platform
// proposes it only when the scheduler's reasons point at the changed constraint (kube_state SchedulingRestorable).
// Written as a strategic-merge patch of this environment: nodeSelector by key, affinity as a whole (its lists replace),
// tolerations as a whole list. Refused: Helm environments, custom resources (JSON patch), a nodeSelector key or an
// affinity kind the change ADDED (removing needs a null / a human), no history (shallow clone), no earlier revision that
// differs.
const OpRestoreScheduling = "restore-scheduling"

type podScheduling struct {
	NodeSelector map[string]string
	Affinity     map[string]any
	Tolerations  []any
}

func schedulingOf(o map[string]any) podScheduling {
	ps := podScheduling{NodeSelector: map[string]string{}, Affinity: map[string]any{}}
	spec, _ := o["spec"].(map[string]any)
	tpl, _ := spec["template"].(map[string]any)
	pod, _ := tpl["spec"].(map[string]any)
	if ns, ok := pod["nodeSelector"].(map[string]any); ok {
		for k, v := range ns {
			ps.NodeSelector[k] = fmt.Sprint(v)
		}
	}
	if a, ok := pod["affinity"].(map[string]any); ok {
		ps.Affinity = a
	}
	ps.Tolerations, _ = pod["tolerations"].([]any)
	return ps
}

func restoreScheduling(workdir string, target contract.Target, c contract.FixSpec) ([]string, string, error) {
	for k := range c.Fields {
		if k != ProposalField && k != TrackField {
			return nil, "", refuse("restore-scheduling 不接受字段 %s", k)
		}
	}
	if c.Value != nil || c.Path != "" {
		return nil, "", refuse("restore-scheduling 不接受 path / value")
	}
	loc, err := resolve(workdir, target.Namespace, target.Name)
	if err != nil {
		return nil, "", err
	}
	if loc.overlay == "" {
		return nil, "", refuse("%s 是 Helm 环境: 调度约束的回滚需要人改 values", loc.env)
	}
	var firstContainer string
	of := func(root string) (podScheduling, bool, error) {
		objs, _, err := renderEnv(root, loc)
		if err != nil {
			return podScheduling{}, false, err
		}
		o := pick(objs, loc)
		if o == nil {
			return podScheduling{}, false, nil
		}
		if firstContainer == "" {
			if names, _ := containers(o); len(names) > 0 {
				firstContainer = names[0]
			}
		}
		return schedulingOf(o), true, nil
	}
	cur, found, err := of(workdir)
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
		return nil, "", refuse("读不到仓库历史(%v);请人回滚调度约束", err)
	}
	var prev podScheduling
	at := ""
	for _, h := range strings.Fields(string(out)) {
		tmp, err := os.MkdirTemp("", "remedy-sched-")
		if err != nil {
			return nil, "", err
		}
		arch, err := git("archive", "--format=tar", h, "--", loc.app.Dir)
		if err == nil {
			x := exec.CommandContext(ctx, "tar", "-x", "-C", tmp)
			x.Stdin = bytes.NewReader(arch)
			err = x.Run()
		}
		var p podScheduling
		var ok bool
		if err == nil {
			p, ok, err = of(tmp)
		}
		_ = os.RemoveAll(tmp)
		if err != nil || !ok {
			continue
		}
		if !reflect.DeepEqual(p, cur) {
			prev, at = p, h
			break
		}
	}
	if at == "" {
		if sh, _ := git("rev-parse", "--is-shallow-repository"); strings.TrimSpace(string(sh)) == "true" {
			return nil, "", refuse("浅克隆, 看不到调度约束以前的样子;请人回滚")
		}
		return nil, "", refuse("最近的提交里 nodeSelector / affinity / tolerations 一直是现在的样子;没有可恢复的版本(约束没改过: 调度不了是节点或别处的原因)")
	}
	p := &plan{op: OpRestoreScheduling, container: firstContainer}
	if id, ok := c.Fields[ProposalField].(string); ok {
		p.proposal = strings.Join(strings.Fields(id), " ")
	}
	add := func(label string, path []string, value, old string) {
		sg := segs(append([]string{"template", "spec"}, path...)...)
		p.settings = append(p.settings, setting{label: label, path: append([]string{"template", "spec"}, path...), segs: sg, value: value, old: old})
	}
	var keys []string
	for k := range cur.NodeSelector {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, ok := prev.NodeSelector[k]; !ok {
			return nil, "", refuse("nodeSelector %s 是提交 %.12s 之后加上的;删除需要人改", k, at)
		}
	}
	keys = keys[:0]
	for k := range prev.NodeSelector {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if pv := prev.NodeSelector[k]; pv != cur.NodeSelector[k] {
			add("nodeSelector "+k, []string{"nodeSelector", k}, strconv.Quote(pv), cur.NodeSelector[k])
		}
	}
	if !reflect.DeepEqual(prev.Affinity, cur.Affinity) {
		for k := range cur.Affinity {
			if _, ok := prev.Affinity[k]; !ok {
				return nil, "", refuse("affinity.%s 是提交 %.12s 之后加上的;删除需要人改", k, at)
			}
		}
		b, _ := json.Marshal(prev.Affinity)
		cb, _ := json.Marshal(cur.Affinity)
		add("affinity", []string{"affinity"}, string(b), string(cb))
	}
	if !reflect.DeepEqual(prev.Tolerations, cur.Tolerations) {
		pt := prev.Tolerations
		if pt == nil {
			pt = []any{}
		}
		b, _ := json.Marshal(pt)
		cb, _ := json.Marshal(cur.Tolerations)
		add("tolerations", []string{"tolerations"}, string(b), string(cb))
	}
	if len(p.settings) == 0 {
		return nil, "", refuse("提交 %.12s 之前的差别不在 nodeSelector / affinity / tolerations 里;请人看", at)
	}
	w := &kustomizeWriter{root: workdir, loc: loc, plan: p}
	res, err := w.write()
	if err != nil {
		return nil, "", err
	}
	note, err := Validate(workdir, loc)
	if err != nil {
		return nil, "", err
	}
	return res.files, i18n.T("gx.restore-scheduling", at[:12]) + summary(loc, p, res) + note, nil
}
