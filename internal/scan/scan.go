// Package scan: the horizontal scan after a fix (design §6.9). When a fix of one defect class has been verified
// on one workload (a too-low memory limit, a wrong liveness path, a single replica under traffic ...), the other
// workloads in the same scope — the same gitops repository, or only the same namespace — are checked for the same
// latent defect with deterministic checks: the rendered manifests (gitops.Inventory) and, where a threshold needs
// it, read-only Prometheus queries. No model is asked anything.
//
// Every finding carries its evidence (manifest facts and query results) and, where the defect has a mechanical
// fix, a FixSpec built through the same fix templates an AI diagnosis has to use (ai.BuildFix): the caller
// decides whether that fix becomes a PR (lab only; the regular gates still apply) or only a line in the report.
package scan

import (
	"context"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/gitops"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Defect classes.
const (
	ClassProbe    = "probe"    // liveness probe that does not match a healthy endpoint / kills too fast
	ClassMemory   = "memory"   // memory limit too low (below the floor, near the peak, OOMKilled) or missing
	ClassCPU      = "cpu"      // CPU limit throttling the container
	ClassReplicas = "replicas" // a workload serving traffic with one replica and no autoscaler
)

// Trigger: the verified fix the scan starts from.
type Trigger struct {
	Incident string
	Category string
	Change   contract.FixSpec // plugin/op + fields of the fix that worked
	Target   contract.Target  // the fixed workload (namespace, name, repo)
	At       time.Time
}

// Classes: the defect classes a fix addresses (none = nothing to scan for).
func Classes(category string, f contract.FixSpec) []string {
	if f.Plugin != "gitops" {
		return nil
	}
	switch f.Op {
	case gitops.OpSetProbe:
		return []string{ClassProbe}
	case gitops.OpSetReplicas, gitops.OpScaleOut:
		return []string{ClassReplicas}
	case gitops.OpSetResources:
		var out []string
		if f.Fields["limits.memory"] != nil || f.Fields["requests.memory"] != nil {
			out = append(out, ClassMemory)
		}
		if f.Fields["limits.cpu"] != nil || f.Fields["requests.cpu"] != nil {
			out = append(out, ClassCPU)
		}
		return out
	}
	return nil
}

// Severity of a finding.
const (
	Active = "active" // the metrics show it hurting now (restarts, OOMKilled, near the limit, throttled)
	Latent = "latent" // only the manifest shows it
)

// Finding: one workload / container with the defect.
type Finding struct {
	Class     string              `json:"class"`
	Checks    []string            `json:"checks"` // ids of the checks that fired
	Namespace string              `json:"namespace"`
	Workload  string              `json:"workload"`
	Kind      string              `json:"kind"`
	Container string              `json:"container,omitempty"`
	Severity  string              `json:"severity"`
	Summary   string              `json:"summary"` // Chinese, one line
	Evidence  []contract.Evidence `json:"evidence"`
	Category  string              `json:"category"`      // the diagnosis category a fix of it carries
	Fix       *contract.FixSpec   `json:"fix,omitempty"` // nil = report only (no mechanical fix)
	FixNote   string              `json:"fix_note,omitempty"`
	Handled   string              `json:"handled,omitempty"` // an open incident already working on this workload
}

// Report: what one scan found.
type Report struct {
	Trigger  Trigger   `json:"trigger"`
	Classes  []string  `json:"classes"`
	Scope    string    `json:"scope"`
	Findings []Finding `json:"findings"`
	Clean    []string  `json:"clean"`   // workloads checked without a finding (namespace/name)
	Skipped  []string  `json:"skipped"` // not checked, with why
	Errors   []string  `json:"errors,omitempty"`
	At       time.Time `json:"at"`
}

// Checkouter: a fresh working copy of a repo's default branch (port.Forge has it).
type Checkouter interface {
	Checkout(ctx context.Context, repo string) (string, error)
}

// Scanner: see the package doc.
type Scanner struct {
	Forge  Checkouter
	Source port.Source // optional: metric checks are skipped without it (the report says so)
	// Scope: "repo" (default: every environment of every application of the target's gitops repository) or
	// "namespace" (only the target's environment).
	Scope string
	// MemoryFloor: a memory limit below this is a finding on its own (default 32Mi).
	MemoryFloor int64
	// NearLimit: peak working set / limit at or above this is a finding (default 0.85).
	NearLimit float64
	// Throttled: CPU throttled-period ratio at or above this is a finding (default 0.25).
	Throttled float64
	// Window: how far back the metric checks look (default 1h).
	Window time.Duration
	Now    func() time.Time
}

func (s *Scanner) floor() int64 {
	if s.MemoryFloor > 0 {
		return s.MemoryFloor
	}
	return 32 << 20
}

func (s *Scanner) near() float64 {
	if s.NearLimit > 0 {
		return s.NearLimit
	}
	return 0.85
}

func (s *Scanner) throttled() float64 {
	if s.Throttled > 0 {
		return s.Throttled
	}
	return 0.25
}

func (s *Scanner) window() string {
	d := s.Window
	if d <= 0 {
		d = time.Hour
	}
	return strconv.Itoa(int(d.Minutes())) + "m"
}

func (s *Scanner) scope() string {
	if s.Scope == "namespace" {
		return "namespace"
	}
	return "repo"
}

// Scan checks the scope of t's target for the defect classes of t's fix. busy: namespace/name → id of an open
// incident on that workload (its finding is reported as handled and gets no fix of its own).
func (s *Scanner) Scan(ctx context.Context, t Trigger, busy map[string]string) (Report, error) {
	now := time.Now().UTC()
	if s.Now != nil {
		now = s.Now().UTC()
	}
	rep := Report{Trigger: t, Classes: Classes(t.Category, t.Change), Scope: s.scope(), At: now}
	if len(rep.Classes) == 0 {
		return rep, nil
	}
	if t.Target.Repo == "" {
		return rep, fmt.Errorf("scan: the fixed target has no repo")
	}
	dir, err := s.Forge.Checkout(ctx, t.Target.Repo)
	if err != nil {
		return rep, fmt.Errorf("scan: checkout %s: %w", t.Target.Repo, err)
	}
	defer os.RemoveAll(dir)
	ws, errs, err := gitops.Inventory(dir)
	if err != nil {
		return rep, fmt.Errorf("scan: %w", err)
	}
	for _, e := range errs {
		rep.Errors = append(rep.Errors, e.Error())
	}
	var ref *gitops.Workload // the fixed workload as it is now (after the fix): the healthy reference
	for i := range ws {
		if ws[i].Namespace == t.Target.Namespace && ws[i].Name == t.Target.Name {
			ref = &ws[i]
		}
	}
	for _, w := range ws {
		key := w.Namespace + "/" + w.Name
		switch {
		case w.Namespace == t.Target.Namespace && w.Name == t.Target.Name:
			continue // the fixed one
		case s.scope() == "namespace" && w.Namespace != t.Target.Namespace:
			continue
		}
		var fs []Finding
		for _, c := range rep.Classes {
			f, skip := s.check(ctx, c, t, w, ref, now)
			if skip != "" {
				rep.Skipped = append(rep.Skipped, key+": "+skip)
			}
			fs = append(fs, f...)
		}
		if len(fs) == 0 {
			rep.Clean = append(rep.Clean, key)
			continue
		}
		for i := range fs {
			if id := busy[key]; id != "" {
				fs[i].Handled = id
			}
		}
		rep.Findings = append(rep.Findings, fs...)
	}
	sortFindings(rep.Findings)
	return rep, nil
}

func (s *Scanner) check(ctx context.Context, class string, t Trigger, w gitops.Workload, ref *gitops.Workload, now time.Time) ([]Finding, string) {
	switch class {
	case ClassProbe:
		return s.probe(ctx, t, w, now), ""
	case ClassMemory:
		return s.memory(ctx, t, w, now), ""
	case ClassCPU:
		if s.Source == nil {
			return nil, "CPU 节流只能从指标看出, 没有配置指标来源"
		}
		return s.cpu(ctx, t, w, now), ""
	case ClassReplicas:
		return s.replicas(ctx, t, w, now), ""
	}
	return nil, ""
}

// ---------------------------------------------------------------- evidence helpers

func manifest(name, query, text string, at time.Time) contract.Evidence {
	return contract.Evidence{Name: name, Source: "manifest", Query: query, Text: text, At: at}
}

// metric runs one instant query; ok = it answered with a value.
func (s *Scanner) metric(ctx context.Context, name, q string, now time.Time) (contract.Evidence, bool) {
	ev := contract.Evidence{Name: name, Source: "prometheus", Query: q, Window: s.window(), At: now}
	if s.Source == nil {
		return ev, false
	}
	ev.Source = s.Source.Name()
	res, err := s.Source.Query(ctx, port.Query{Source: s.Source.Name(), Expr: q, At: now, Name: name})
	if err != nil {
		ev.Text = "查询失败: " + err.Error()
		return ev, false
	}
	if res.Value == nil {
		ev.Text = "无数据"
		return ev, false
	}
	v := *res.Value
	ev.Value = &v
	return ev, true
}

func podRe(w gitops.Workload) string {
	return w.Name + "-.*"
}

func mib(b int64) string {
	if b%(1<<20) == 0 {
		return strconv.FormatInt(b>>20, 10) + "Mi"
	}
	return fmt.Sprintf("%.1fMi", float64(b)/(1<<20))
}

// ---------------------------------------------------------------- probe

// probe: a liveness probe whose httpGet path differs from the readiness probe's (same port): the readiness path
// is the one the container is known to answer, so a liveness on another path is the classic wrong-path defect;
// and a liveness that kills within 15 s of failing (period × failureThreshold). Fix = the trigger's probe fix
// applied to this container: liveness path = its own readiness path, timing as the trigger fix set it.
func (s *Scanner) probe(ctx context.Context, t Trigger, w gitops.Workload, now time.Time) []Finding {
	var out []Finding
	for _, c := range w.Containers() {
		live, _ := gitops.GetAny(c.Spec, "livenessProbe").(map[string]any)
		if live == nil {
			continue
		}
		ready, _ := gitops.GetAny(c.Spec, "readinessProbe").(map[string]any)
		lp, lport := gitops.Get(live, "httpGet", "path"), gitops.Get(live, "httpGet", "port")
		rp, rport := "", ""
		if ready != nil {
			rp, rport = gitops.Get(ready, "httpGet", "path"), gitops.Get(ready, "httpGet", "port")
		}
		var checks, why []string
		ev := []contract.Evidence{}
		params := map[string]any{"probe": "liveness", "container": c.Name}
		if lp != "" && rp != "" && lport == rport && lp != rp {
			checks = append(checks, "liveness-path-differs")
			why = append(why, fmt.Sprintf("存活探针路径 %s ≠ 就绪探针路径 %s(同一端口 %s)", lp, rp, lport))
			ev = append(ev, manifest("liveness_path", w.Kind+"/"+w.Name+" "+c.Name+".livenessProbe.httpGet", lp+" @ "+lport, now),
				manifest("readiness_path", w.Kind+"/"+w.Name+" "+c.Name+".readinessProbe.httpGet", rp+" @ "+rport, now))
			params["path"] = rp
		}
		period, threshold := intOr(gitops.Get(live, "periodSeconds"), 10), intOr(gitops.Get(live, "failureThreshold"), 3)
		if period*threshold < 15 {
			checks = append(checks, "liveness-too-aggressive")
			why = append(why, fmt.Sprintf("存活探针 %ds × %d 次失败就重启(< 15s)", period, threshold))
			ev = append(ev, manifest("liveness_timing", w.Kind+"/"+w.Name+" "+c.Name+".livenessProbe", fmt.Sprintf("periodSeconds %d, failureThreshold %d, timeoutSeconds %s", period, threshold, orDefault(gitops.Get(live, "timeoutSeconds"), "1")), now))
		}
		if len(checks) == 0 {
			continue
		}
		// timing fields of the verified fix, so the sibling gets the same probe behaviour that worked
		for _, k := range []string{"period_seconds", "timeout_seconds", "failure_threshold", "initial_delay_seconds"} {
			if v, ok := t.Change.Fields[k]; ok && t.Change.Fields["probe"] == "liveness" {
				params[k] = v
			}
		}
		if contains(checks, "liveness-too-aggressive") && params["period_seconds"] == nil && params["failure_threshold"] == nil {
			params["period_seconds"], params["failure_threshold"] = 10.0, 3.0
		}
		f := Finding{Class: ClassProbe, Checks: checks, Namespace: w.Namespace, Workload: w.Name, Kind: w.Kind, Container: c.Name,
			Severity: Latent, Summary: strings.Join(why, "; "), Evidence: ev, Category: "probe_misconfiguration"}
		q := fmt.Sprintf(`sum(increase(kube_pod_container_status_restarts_total{namespace=%q,pod=~%q,container=%q}[%s])) or vector(0)`, w.Namespace, podRe(w), c.Name, s.window())
		if e, ok := s.metric(ctx, "restarts", q, now); ok {
			f.Evidence = append(f.Evidence, e)
			if *e.Value > 0 {
				f.Severity = Active
			}
		} else if s.Source != nil {
			f.Evidence = append(f.Evidence, e)
		}
		f.Fix, f.FixNote = build(f.Category, "set-probe", params)
		out = append(out, f)
	}
	return out
}

// ---------------------------------------------------------------- memory

// memory: limits.memory below the floor, peak working set ≥ NearLimit of the limit, or OOMKilled in the window
// (any one fires); no memory limit at all is reported without a fix. Fix = limits.memory raised to the larger of
// twice the current limit, twice the peak, twice the floor and the value the verified fix set — at most 10x the
// current limit (the plugin's step bound) — rounded up to 16Mi.
func (s *Scanner) memory(ctx context.Context, t Trigger, w gitops.Workload, now time.Time) []Finding {
	var out []Finding
	for _, c := range w.Containers() {
		limQ := gitops.Get(c.Spec, "resources", "limits", "memory")
		lim, ok := gitops.MemBytes(limQ)
		if !ok {
			if w.Kind == "CronJob" {
				continue
			}
			out = append(out, Finding{Class: ClassMemory, Checks: []string{"memory-limit-missing"}, Namespace: w.Namespace, Workload: w.Name,
				Kind: w.Kind, Container: c.Name, Severity: Latent, Category: "resource_limit_misconfiguration",
				Summary:  "没有设置 limits.memory(内存用量没有上限, 一个容器可以吃掉节点内存)",
				Evidence: []contract.Evidence{manifest("limits_memory", w.Kind+"/"+w.Name+" "+c.Name+".resources.limits.memory", "(not set)", now)},
				FixNote:  "没有机械的修法(上限要按实际用量定): 只出报告"})
			continue
		}
		var checks, why []string
		ev := []contract.Evidence{manifest("limits_memory", w.Kind+"/"+w.Name+" "+c.Name+".resources.limits.memory", limQ, now)}
		severity := Latent
		if lim < s.floor() {
			checks = append(checks, "memory-limit-below-floor")
			why = append(why, fmt.Sprintf("limits.memory %s 低于下限 %s", limQ, mib(s.floor())))
		}
		peak := int64(0)
		qPeak := fmt.Sprintf(`max(max_over_time(container_memory_working_set_bytes{namespace=%q,pod=~%q,container=%q}[%s]))`, w.Namespace, podRe(w), c.Name, s.window())
		if e, ok := s.metric(ctx, "peak_working_set_bytes", qPeak, now); ok {
			ev = append(ev, e)
			peak = int64(*e.Value)
			if r := float64(peak) / float64(lim); r >= s.near() {
				checks = append(checks, "memory-near-limit")
				why = append(why, fmt.Sprintf("峰值 %s = 上限的 %.0f%%(≥ %.0f%%)", mib(peak), r*100, s.near()*100))
				severity = Active
			}
		} else if s.Source != nil {
			ev = append(ev, e)
		}
		qOOM := fmt.Sprintf(`max(max_over_time(kube_pod_container_status_last_terminated_reason{namespace=%q,pod=~%q,container=%q,reason="OOMKilled"}[%s])) or vector(0)`, w.Namespace, podRe(w), c.Name, s.window())
		if e, ok := s.metric(ctx, "oomkilled", qOOM, now); ok {
			ev = append(ev, e)
			if *e.Value > 0 {
				checks = append(checks, "oomkilled")
				why = append(why, "最近有容器因 OOMKilled 退出")
				severity = Active
			}
		}
		if len(checks) == 0 {
			continue
		}
		want := max(2*lim, 2*peak, 2*s.floor())
		if q, _ := t.Change.Fields["limits.memory"].(string); q != "" {
			if v, ok := gitops.MemBytes(q); ok {
				want = max(want, v)
			}
		}
		want = min(want, 10*lim)
		want = int64(math.Ceil(float64(want)/float64(16<<20))) * (16 << 20)
		if want > 10*lim {
			want -= 16 << 20
		}
		params := map[string]any{"container": c.Name, "limits.memory": mib(want)}
		if req, ok := gitops.MemBytes(gitops.Get(c.Spec, "resources", "requests", "memory")); ok && req > want {
			params["requests.memory"] = mib(want)
		}
		f := Finding{Class: ClassMemory, Checks: checks, Namespace: w.Namespace, Workload: w.Name, Kind: w.Kind, Container: c.Name,
			Severity: severity, Summary: strings.Join(why, "; "), Evidence: ev, Category: "resource_limit_misconfiguration"}
		if w.Kind == "CronJob" {
			f.FixNote = "CronJob 的资源不在修复插件的范围里: 只出报告"
		} else {
			f.Fix, f.FixNote = build(f.Category, "set-resources", params)
		}
		out = append(out, f)
	}
	return out
}

// ---------------------------------------------------------------- cpu

// cpu: the container is throttled for ≥ Throttled of its CFS periods over the window (metrics only: a low CPU limit
// is not a defect without the load). Fix = limits.cpu doubled (or the verified fix's value if larger), ≤ 10x.
func (s *Scanner) cpu(ctx context.Context, t Trigger, w gitops.Workload, now time.Time) []Finding {
	var out []Finding
	for _, c := range w.Containers() {
		limQ := gitops.Get(c.Spec, "resources", "limits", "cpu")
		lim, ok := gitops.MilliCPU(limQ)
		if !ok {
			continue // no limit, no throttling
		}
		q := fmt.Sprintf(`(sum(rate(container_cpu_cfs_throttled_periods_total{namespace=%q,pod=~%q,container=%q}[%s])) / sum(rate(container_cpu_cfs_periods_total{namespace=%q,pod=~%q,container=%q}[%s]))) or vector(0)`,
			w.Namespace, podRe(w), c.Name, s.window(), w.Namespace, podRe(w), c.Name, s.window())
		e, ok := s.metric(ctx, "throttled_ratio", q, now)
		if !ok || *e.Value < s.throttled() {
			continue
		}
		want := 2 * lim
		if q, _ := t.Change.Fields["limits.cpu"].(string); q != "" {
			if v, ok := gitops.MilliCPU(q); ok {
				want = max(want, v)
			}
		}
		want = min(want, 10*lim)
		f := Finding{Class: ClassCPU, Checks: []string{"cpu-throttled"}, Namespace: w.Namespace, Workload: w.Name, Kind: w.Kind, Container: c.Name,
			Severity: Active, Category: "cpu_saturation",
			Summary:  fmt.Sprintf("CPU 被节流 %.0f%% 的周期(≥ %.0f%%), limits.cpu %s", *e.Value*100, s.throttled()*100, limQ),
			Evidence: []contract.Evidence{manifest("limits_cpu", w.Kind+"/"+w.Name+" "+c.Name+".resources.limits.cpu", limQ, now), e}}
		if w.Kind == "CronJob" {
			f.FixNote = "CronJob 的资源不在修复插件的范围里: 只出报告"
		} else {
			f.Fix, f.FixNote = build(f.Category, "set-cpu", map[string]any{"container": c.Name, "limits.cpu": strconv.FormatInt(want, 10) + "m"})
		}
		out = append(out, f)
	}
	return out
}

// ---------------------------------------------------------------- replicas

// replicas: a Deployment / Rollout that serves traffic (a Service selects it) with one replica and no HPA — one
// pod restart is an outage, and a traffic spike has nowhere to go. Not checked: StatefulSets, Recreate deployments
// and pods with a persistent volume claim (databases: a second replica is not a fix there).
// Fix = 2 replicas.
func (s *Scanner) replicas(ctx context.Context, t Trigger, w gitops.Workload, now time.Time) []Finding {
	n, ok := w.Replicas()
	if !ok || w.Kind == "StatefulSet" || !w.Exposed || w.HPA || n >= 2 || !scalable(w) {
		return nil
	}
	f := Finding{Class: ClassReplicas, Checks: []string{"single-replica-exposed"}, Namespace: w.Namespace, Workload: w.Name, Kind: w.Kind,
		Severity: Latent, Category: "traffic_spike",
		Summary: fmt.Sprintf("对外提供服务(有 Service 选中它)但只有 %d 个副本、没有 HPA", n),
		Evidence: []contract.Evidence{manifest("replicas", w.Kind+"/"+w.Name+".spec.replicas", strconv.Itoa(n), now),
			manifest("exposed", "Service selector → "+w.Name, "true", now), manifest("hpa", "HorizontalPodAutoscaler → "+w.Name, "none", now)}}
	cs := w.Containers()
	if len(cs) > 0 {
		c := cs[0]
		if lim, ok := gitops.MilliCPU(gitops.Get(c.Spec, "resources", "limits", "cpu")); ok && lim > 0 {
			q := fmt.Sprintf(`sum(rate(container_cpu_usage_seconds_total{namespace=%q,pod=~%q,container=%q}[%s])) / %g`, w.Namespace, podRe(w), c.Name, s.window(), float64(lim)/1000*float64(n))
			if e, ok := s.metric(ctx, "cpu_of_limit", q, now); ok {
				f.Evidence = append(f.Evidence, e)
				if *e.Value >= 0.8 {
					f.Severity = Active
				}
			}
		}
	}
	f.Fix, f.FixNote = build(f.Category, "set-replicas", map[string]any{"replicas": 2.0})
	return []Finding{f}
}

// scalable: more replicas of it can run side by side — not a Recreate deployment, no persistent volume claim (a
// ReadWriteOnce volume, a database).
func scalable(w gitops.Workload) bool {
	if gitops.Get(w.Object, "spec", "strategy", "type") == "Recreate" {
		return false
	}
	vols, _ := gitops.GetAny(w.Object, "spec", "template", "spec", "volumes").([]any)
	for _, v := range vols {
		if m, _ := v.(map[string]any); m != nil && m["persistentVolumeClaim"] != nil {
			return false
		}
	}
	return true
}

// build: a template fix, or why there is none.
func build(category, template string, params map[string]any) (*contract.FixSpec, string) {
	f, err := ai.BuildFix(category, template, params)
	if err != nil {
		return nil, "修法模板拒绝: " + err.Error()
	}
	return f, ""
}

func intOr(s string, d int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return d
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// sortFindings: active first, then namespace / workload.
func sortFindings(fs []Finding) {
	sort.SliceStable(fs, func(i, j int) bool {
		if (fs[i].Severity == Active) != (fs[j].Severity == Active) {
			return fs[i].Severity == Active
		}
		if fs[i].Namespace != fs[j].Namespace {
			return fs[i].Namespace < fs[j].Namespace
		}
		return fs[i].Workload < fs[j].Workload
	})
}
