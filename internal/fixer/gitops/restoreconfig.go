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

// OpRestoreConfig (design §6.8): put a container's configuration — command, args, env values — back to the last
// revision of the environment where it was different, found by rendering the repository's history like restore-probe.
// For a crash loop after a configuration change: the release is undone instead of guessing a new value. Written as a
// strategic-merge patch of this environment (env by name; command / args as whole lists). Refused: Helm environments,
// custom resources (JSON patch), an env variable the change ADDED (removing it is a human change), an overlay that
// already overrides command / args, no history (shallow clone), or no earlier revision that differs.
const OpRestoreConfig = "restore-config"

type containerConfig struct {
	Command, Args []string
	Env           map[string]string
}

func configOf(c map[string]any) containerConfig {
	cc := containerConfig{Env: map[string]string{}}
	strs := func(v any) []string {
		l, _ := v.([]any)
		var out []string
		for _, x := range l {
			out = append(out, fmt.Sprint(x))
		}
		return out
	}
	cc.Command, cc.Args = strs(c["command"]), strs(c["args"])
	env, _ := c["env"].([]any)
	for _, e := range env {
		m, _ := e.(map[string]any)
		if n, ok := m["name"].(string); ok {
			if v, ok := m["value"]; ok {
				cc.Env[n] = fmt.Sprint(v)
			} else {
				cc.Env[n] = "<valueFrom>"
			}
		}
	}
	return cc
}

func restoreConfig(workdir string, target contract.Target, c contract.FixSpec) ([]string, string, error) {
	for k := range c.Fields {
		if k != "container" && k != ProposalField && k != TrackField {
			return nil, "", refuse("restore-config 不接受字段 %s", k)
		}
	}
	if c.Value != nil || c.Path != "" {
		return nil, "", refuse("restore-config 不接受 path / value")
	}
	loc, err := resolve(workdir, target.Namespace, target.Name)
	if err != nil {
		return nil, "", err
	}
	if loc.overlay == "" {
		return nil, "", refuse("%s 是 Helm 环境: 容器配置的回滚需要人改 values", loc.env)
	}
	want, _ := fieldString(c.Fields, "container")
	cfgOf := func(root string) (containerConfig, string, bool, error) {
		objs, _, err := renderEnv(root, loc)
		if err != nil {
			return containerConfig{}, "", false, err
		}
		o := pick(objs, loc)
		if o == nil {
			return containerConfig{}, "", false, nil
		}
		names, byName := containers(o)
		cn, err := pickContainer(want, loc.container, names, loc.kind+"/"+loc.name)
		if err != nil {
			return containerConfig{}, "", false, err
		}
		return configOf(byName[cn]), cn, true, nil
	}
	cur, container, found, err := cfgOf(workdir)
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
		return nil, "", refuse("读不到仓库历史(%v);请人回滚配置", err)
	}
	var prev containerConfig
	at := ""
	for _, h := range strings.Fields(string(out)) {
		tmp, err := os.MkdirTemp("", "remedy-config-")
		if err != nil {
			return nil, "", err
		}
		arch, err := git("archive", "--format=tar", h, "--", loc.app.Dir)
		if err == nil {
			x := exec.CommandContext(ctx, "tar", "-x", "-C", tmp)
			x.Stdin = bytes.NewReader(arch)
			err = x.Run()
		}
		var p containerConfig
		var ok bool
		if err == nil {
			p, _, ok, err = cfgOf(tmp)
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
			return nil, "", refuse("浅克隆, 看不到配置以前的样子;请人回滚")
		}
		return nil, "", refuse("最近的提交里容器 %s 的 command / args / env 一直是现在的样子;没有可恢复的版本", container)
	}
	p := &plan{op: OpRestoreConfig, container: container}
	if id, ok := c.Fields[ProposalField].(string); ok {
		p.proposal = strings.Join(strings.Fields(id), " ")
	}
	var names []string
	for n := range cur.Env {
		names = append(names, n)
	}
	for n := range prev.Env {
		if _, ok := cur.Env[n]; !ok {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		pv, inPrev := prev.Env[n]
		cv, inCur := cur.Env[n]
		switch {
		case !inPrev:
			return nil, "", refuse("env %s 是提交 %.12s 之后加上的;删除环境变量需要人改", n, at)
		case pv == "<valueFrom>" || cv == "<valueFrom>":
			if pv != cv {
				return nil, "", refuse("env %s 用 valueFrom(Secret / ConfigMap 引用)且有变化;请人恢复", n)
			}
		case !inCur || pv != cv:
			p.settings = append(p.settings, setting{label: "env " + n, segs: []seg{{key: "env", name: n}, {key: "value"}},
				value: strconv.Quote(pv), old: cv, container: true})
		}
	}
	for _, l := range []struct {
		key        string
		prev, curr []string
	}{{"command", prev.Command, cur.Command}, {"args", prev.Args, cur.Args}} {
		if reflect.DeepEqual(l.prev, l.curr) {
			continue
		}
		if len(l.prev) == 0 {
			return nil, "", refuse("提交 %.12s 之前的版本没有 %s(是那次改动加上的);删除需要人改", at, l.key)
		}
		b, _ := json.Marshal(l.prev)
		cb, _ := json.Marshal(l.curr)
		p.settings = append(p.settings, setting{label: l.key, segs: []seg{{key: l.key}}, value: string(b), old: string(cb), container: true})
	}
	if len(p.settings) == 0 {
		return nil, "", refuse("提交 %.12s 之前的差别不在 command / args / env 的值里;请人看", at)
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
	return res.files, i18n.T("gx.restore-config", container, at[:12]) + summary(loc, p, res) + note, nil
}
