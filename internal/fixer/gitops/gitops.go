// Package gitops: the gitops fixer plugin (executable remedy-fixer-gitops). It lands L1 fixes —
// container resources, probes, replicas — in a GitOps repository laid out like gitops-manifests
// (<app>/app.yaml registers each application; kustomize overlays per environment or a Helm chart with
// values-<env>.yaml), for exactly one environment:
//
//   - kustomize: a patch file in <app>/<overlays>/<env>/ (created and referenced from that overlay's
//     kustomization.yaml when absent, edited when present); replicas go to the overlay's `replicas:`
//     entry when it has one (kustomize applies it after patches). Base manifests, shared by every
//     environment, are never edited.
//   - Helm: the key of values-<env>.yaml that the chart's template reads; when the chart does not
//     expose the field in values, the fix is refused (changing the chart would change every environment).
//
// Edits are minimal and keep comments; every changed line carries `# remedy: <proposal id>`. Values
// are validated (Kubernetes quantities, replicas 1..50, probe fields in sane ranges) and an ambiguous
// target is refused rather than guessed.
package gitops

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// ProposalField: the Fields key carrying the proposal id (same as the api-factory plugin).
const ProposalField = "remedy_proposal"

// TrackField: the Fields key saying the change is a mitigation (propose.TrackField). A mitigation's
// set-resources may only raise the memory limit.
const TrackField = "remedy_track"

// Op names (internal/ai/vocab.go FixOps["gitops"] declares the same).
const (
	OpSetResources = "set-resources"
	OpSetProbe     = "set-probe"
	OpSetReplicas  = "set-replicas"
	// mitigations (design §6.7)
	OpRollback = "rollback"  // the workload's image tag back to the previous version (rollback.go)
	OpScaleOut = "scale-out" // replicas + by (1..10)
)

// MaxScaleOut: replicas a single scale-out may add.
const MaxScaleOut = 10

// Ops: the supported change ops (capabilities).
func Ops() []string {
	return []string{OpSetResources, OpSetProbe, OpSetReplicas, OpRollback, OpScaleOut, OpRevert, OpResync, OpRestoreProbe, OpRestoreConfig, OpRestoreScheduling}
}

// PlatformOps: ops only the platform itself proposes from its own facts (never a model's choice): revert (regression
// watch), resync (drift check), restore-config (a recent configuration change of a crash-looping container), restore-scheduling (a recent
// scheduling-constraint change the scheduler's reasons point at).
func PlatformOps() []string {
	return []string{OpRevert, OpResync, OpRestoreConfig, OpRestoreScheduling}
}

// Handle answers one plugin/v1 request.
func Handle(req contract.PluginRequest) contract.PluginResponse {
	fail := func(err error) contract.PluginResponse {
		return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: false, Error: err.Error()}
	}
	if req.Schema != contract.SchemaPlugin {
		return fail(fmt.Errorf("schema %q, want %s", req.Schema, contract.SchemaPlugin))
	}
	switch req.Op {
	case "capabilities":
		return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, Ops: Ops()}
	case "apply":
		if req.Change == nil || req.Workdir == "" {
			return fail(fmt.Errorf("apply needs workdir and change"))
		}
		var target contract.Target
		if req.Target != nil {
			target = *req.Target
		}
		files, summary, err := Apply(req.Workdir, target, *req.Change)
		if err != nil {
			return fail(err)
		}
		return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, FilesChanged: files, Summary: summary}
	default:
		return fail(fmt.Errorf("unknown op %q (capabilities | apply)", req.Op))
	}
}

// setting: one field to write. container == true: relative to the container; else to the workload spec.
type setting struct {
	label     string // for the summary: limits.memory, periodSeconds, replicas
	path      []string
	value     string // YAML scalar text
	size      int64  // resources: millicores / bytes (0 otherwise)
	container bool
	// segs: a path through keyed lists (env by name) instead of path; old: the value it replaces (restore-config)
	segs []seg
	old  string
	// initName: the setting is under this init container (initContainers[name=…]); pod: segs start at the pod spec
	initName string
	pod      bool
}

// plan: a validated change.
type plan struct {
	op        string
	container string // requested container ("" = resolve)
	probe     string // livenessProbe ... (set-probe)
	settings  []setting
	proposal  string
	file      string // change.File when given: must be the file this environment's change belongs in

	mitigation bool // TrackField = mitigation
	scaleBy    int  // scale-out: op is set-replicas, the value is current + scaleBy (set by the writer)
	// rollback: the versions the platform expects (from its recent-change record); "" = not given
	from, to string
}

// fileOK: when the change names a file, it must be one of the files about to be written.
func (p *plan) fileOK(files ...string) error {
	if p.file == "" {
		return nil
	}
	for _, f := range files {
		if f == p.file {
			return nil
		}
	}
	return refuse("修法指定的文件 %s 不是这个环境该改的文件(%s);不写", p.file, strings.Join(files, ", "))
}

func (p *plan) note() string {
	if p.proposal == "" {
		return "remedy"
	}
	return "remedy: " + p.proposal
}

// parse validates the FixSpec into a plan. Unknown fields and out-of-range values are refused.
func parse(c contract.FixSpec) (*plan, error) {
	p := &plan{op: c.Op}
	if id, ok := c.Fields[ProposalField].(string); ok {
		p.proposal = strings.Join(strings.Fields(id), " ")
	}
	if t, _ := c.Fields[TrackField].(string); t == "mitigation" {
		p.mitigation = true
	}
	allowed := map[string]bool{ProposalField: true, TrackField: true}
	switch c.Op {
	case OpSetResources:
		allowed["container"] = true
		for _, k := range resourceKeys {
			allowed[k] = true
		}
	case OpSetProbe:
		for _, k := range []string{"container", "probe", "path", "port"} {
			allowed[k] = true
		}
		for _, pi := range probeInts {
			allowed[pi.field] = true
		}
	case OpSetReplicas:
	case OpRollback:
		allowed["container"], allowed["from"], allowed["to"] = true, true, true
	case OpScaleOut:
		allowed["by"] = true
	default:
		return nil, refuse("不支持的操作 %q(支持: %s)", c.Op, strings.Join(Ops(), ", "))
	}
	var unknown []string
	for k := range c.Fields {
		if !allowed[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, refuse("%s 不接受字段 %s", c.Op, strings.Join(unknown, ", "))
	}
	if s, ok := fieldString(c.Fields, "container"); ok {
		if !portNameRe.MatchString(s) && !dnsLabel(s) {
			return nil, refuse("container %q 不是合法的容器名", s)
		}
		p.container = s
	}
	switch c.Op {
	case OpSetResources:
		if c.Value != nil || c.Path != "" {
			return nil, refuse("set-resources 的值写在 fields(limits.memory 等),不接受 path / value")
		}
		for _, k := range resourceKeys {
			v, ok := c.Fields[k]
			if !ok || v == nil {
				continue
			}
			q, n, err := quantity(k, v)
			if err != nil {
				return nil, refuse("%v", err)
			}
			kind, res, _ := strings.Cut(k, ".")
			p.settings = append(p.settings, setting{label: k, path: []string{"resources", kind, res}, value: q, size: n, container: true})
		}
		if len(p.settings) == 0 {
			return nil, refuse("set-resources 至少要有 limits / requests 的 cpu / memory / ephemeral-storage 之一")
		}
		// within the change: a request may not exceed the limit
		for _, r := range resourceNames {
			req, lim := p.find("requests."+r), p.find("limits."+r)
			if req != nil && lim != nil && req.size > lim.size {
				return nil, refuse("requests.%s(%s)大于 limits.%s(%s)", r, req.value, r, lim.value)
			}
		}
	case OpSetProbe:
		if c.Value != nil || c.Path != "" {
			return nil, refuse("set-probe 的值写在 fields,不接受 path / value")
		}
		kind, _ := fieldString(c.Fields, "probe")
		p.probe = probeKinds[kind]
		if p.probe == "" {
			return nil, refuse("probe 要是 liveness / readiness / startup(got %q)", kind)
		}
		if s, ok := fieldString(c.Fields, "path"); ok {
			if !pathRe.MatchString(s) {
				return nil, refuse("probe path %q 不合法(要以 / 开头,只含 URL 安全字符)", s)
			}
			p.settings = append(p.settings, setting{label: "httpGet.path", path: []string{p.probe, "httpGet", "path"}, value: s, container: true})
		}
		if v, ok := c.Fields["port"]; ok && v != nil {
			port, err := portValue(v)
			if err != nil {
				return nil, err
			}
			p.settings = append(p.settings, setting{label: "httpGet.port", path: []string{p.probe, "httpGet", "port"}, value: port, container: true})
		}
		for _, pi := range probeInts {
			v, ok := c.Fields[pi.field]
			if !ok || v == nil {
				continue
			}
			n, err := integer(pi.field, v, pi.min, pi.max)
			if err != nil {
				return nil, refuse("%v", err)
			}
			p.settings = append(p.settings, setting{label: pi.k8s, path: []string{p.probe, pi.k8s}, value: strconv.Itoa(n), container: true})
		}
		if len(p.settings) == 0 {
			return nil, refuse("set-probe 没有要改的字段(path / port / initial_delay_seconds / period_seconds / timeout_seconds / failure_threshold)")
		}
	case OpSetReplicas:
		if c.Path != "" && c.Path != "replicas" {
			return nil, refuse("set-replicas 不接受 path %q", c.Path)
		}
		n, err := integer("replicas", c.Value, MinReplicas, MaxReplicas)
		if err != nil {
			return nil, refuse("%v", err)
		}
		p.settings = []setting{{label: "replicas", path: []string{"replicas"}, value: strconv.Itoa(n)}}
	case OpScaleOut:
		if c.Value != nil || c.Path != "" {
			return nil, refuse("scale-out 的增量写在 fields.by,不接受 path / value")
		}
		n, err := integer("by", c.Fields["by"], 1, MaxScaleOut)
		if err != nil {
			return nil, refuse("%v", err)
		}
		// from here on it is a set-replicas whose value the writer computes from the current count
		p.op, p.scaleBy = OpSetReplicas, n
		p.settings = []setting{{label: "replicas", path: []string{"replicas"}}}
	case OpRollback:
		if c.Value != nil || c.Path != "" {
			return nil, refuse("rollback 不接受 path / value(版本从仓库历史和平台的上线记录得出)")
		}
		for _, k := range []string{"from", "to"} {
			if v, ok := fieldString(c.Fields, k); ok {
				if !tagRe.MatchString(v) && !digestRe.MatchString(v) { // a tag, or a digest when the image is pinned by digest
					return nil, refuse("%s = %q 不是合法的镜像 tag 或 digest", k, v)
				}
				if k == "from" {
					p.from = v
				} else {
					p.to = v
				}
			}
		}
		if p.from != "" && p.from == p.to {
			return nil, refuse("from 和 to 是同一个版本 %s", p.from)
		}
	}
	return p, nil
}

// scaled: the replicas value of a scale-out, from the current count (bounded by MaxReplicas).
func (p *plan) scaled(current string) error {
	if p.scaleBy == 0 {
		return nil
	}
	cur := 1 // Kubernetes default when replicas is not set
	if current != "" {
		n, err := strconv.Atoi(current)
		if err != nil {
			return refuse("现在的副本数 %q 不是整数(可能是模板);需要人改", current)
		}
		cur = n
	}
	n := cur + p.scaleBy
	if n > MaxReplicas {
		return refuse("扩容后副本数 %d 超过上限 %d", n, MaxReplicas)
	}
	p.settings[0].value = strconv.Itoa(n)
	p.settings[0].label = fmt.Sprintf("replicas(扩容 +%d)", p.scaleBy)
	return nil
}

func (p *plan) find(label string) *setting {
	for i := range p.settings {
		if p.settings[i].label == label {
			return &p.settings[i]
		}
	}
	return nil
}

func dnsLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 {
		return false
	}
	for i, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' && i > 0 && i < len(s)-1
		if !ok {
			return false
		}
	}
	return true
}

// portValue: a port number (1..65535) or a named container port.
func portValue(v any) (string, error) {
	if s, ok := v.(string); ok && !isDigits(s) {
		if !portNameRe.MatchString(s) {
			return "", refuse("port %q 既不是端口号也不是合法的端口名", s)
		}
		return s, nil
	}
	n, err := integer("port", v, 1, 65535)
	if err != nil {
		return "", refuse("%v", err)
	}
	return strconv.Itoa(n), nil
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// Apply lands change in the checkout at workdir; returns the changed files (relative) and a summary.
func Apply(workdir string, target contract.Target, change contract.FixSpec) ([]string, string, error) {
	if change.Plugin != "" && change.Plugin != "gitops" {
		return nil, "", refuse("change is for plugin %s", change.Plugin)
	}
	if change.Op == OpRevert {
		return revert(workdir, target, change)
	}
	if change.Op == OpResync {
		return resync(workdir, target, change)
	}
	if change.Op == OpRestoreProbe {
		return restoreProbe(workdir, target, change)
	}
	if change.Op == OpRestoreConfig {
		return restoreConfig(workdir, target, change)
	}
	if change.Op == OpRestoreScheduling {
		return restoreScheduling(workdir, target, change)
	}
	p, err := parse(change)
	if err != nil {
		return nil, "", err
	}
	if change.File != "" {
		if p.file, err = clean(change.File); err != nil {
			return nil, "", refuse("%v", err)
		}
	}
	loc, err := resolve(workdir, target.Namespace, target.Name)
	if err != nil {
		return nil, "", err
	}
	if change.Op == OpRollback {
		res, err := (&rollbackWriter{root: workdir, loc: loc, plan: p}).write()
		if err != nil {
			return nil, "", err
		}
		note, err := Validate(workdir, loc) // dry-run: the environment still renders (render.go)
		if err != nil {
			return nil, "", err
		}
		return res.files, rollbackSummary(loc, res) + note, nil
	}
	var w writer
	if loc.overlay != "" {
		w = &kustomizeWriter{root: workdir, loc: loc, plan: p}
	} else {
		w = &helmWriter{root: workdir, loc: loc, plan: p}
	}
	res, err := w.write()
	if err != nil {
		return nil, "", err
	}
	note, err := Validate(workdir, loc) // dry-run: the environment still renders (render.go)
	if err != nil {
		return nil, "", err
	}
	return res.files, summary(loc, p, res) + note, nil
}

type writer interface{ write() (*result, error) }

// result: what a writer did.
type result struct {
	files   []string // changed / created, relative, slash-separated
	where   string   // the file holding the values
	changes []string // "limits.memory 64Mi → 128Mi"
}

// change text for one setting: old → new (old "" = not set before).
func changeText(s setting, old string) string {
	if old == "" {
		return i18n.T("gx.was-unset", s.label, s.value)
	}
	return s.label + " " + old + " → " + s.value
}

func summary(loc *location, p *plan, r *result) string {
	what := loc.kind + "/" + loc.name
	if loc.kind == "" {
		what = loc.name
	}
	if loc.container != "" && p.op != OpSetReplicas {
		what += i18n.T("gx.container", loc.container)
	}
	if p.probe != "" {
		what += i18n.T("gx.probe-of", p.probe)
	}
	return i18n.T("gx.summary",
		loc.app.Dir, loc.env, what, strings.Join(r.changes, ", "), r.where)
}
