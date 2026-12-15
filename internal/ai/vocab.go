package ai

import (
	"fmt"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/policy"
)

// CategoryInfo: one category of the fixed vocabulary and the layer its fix belongs to (design §3).
type CategoryInfo struct {
	Layer contract.Layer
	Desc  string // shown to the model
}

// Categories: the fixed vocabulary. The first block is the root_cause_category vocabulary of the
// incident bundle dataset (internal/source/bundle); the second block are the rule categories of the
// design (§4.1). A model's category outside this table is rejected.
var Categories = map[string]CategoryInfo{
	// dataset vocabulary
	"memory_leak":                     {contract.L3Code, "heap / off-heap usage grows monotonically until the limit (a code defect)"},
	"resource_limit_misconfiguration": {contract.L1Config, "memory/cpu limit or JVM sizing (-Xmx, MaxRAMPercentage) leaves no headroom; usage is flat, not growing"},
	"cpu_saturation":                  {contract.L1Config, "CPU pinned at its limit / throttled, latency rises"},
	"crash_loop_bad_config":           {contract.L1Config, "the process fails at startup because of its configuration (bad flag, missing file, bad env)"},
	"auth_credential_failure": {contract.L1Config, "the workload or what it connects to rejects its credentials (wrong, expired or rotated " +
		"user / password / token / certificate): authentication errors in its logs or responses while it otherwise starts. Not a bad flag, " +
		"missing file or other bad env (crash_loop_bad_config), not image registry auth (image_config_error). Report-only: a human " +
		"checks or restores the credentials; there is no automatic fix"},
	"probe_misconfiguration":   {contract.L1Config, "liveness/readiness probe too strict or wrong, healthy containers killed or kept out of traffic"},
	"scheduling_failure":       {contract.L1Config, "pod cannot be scheduled (resources, node selector, volume)"},
	"image_config_error":       {contract.L1Config, "image cannot be pulled (name, tag, registry auth)"},
	"dependency_failure":       {contract.L0NoFix, "a downstream dependency (DB/API/MQ) refuses, times out or errors"},
	"db_latency":               {contract.L0NoFix, "the database is slow"},
	"db_connection_exhaustion": {contract.L1Config, "the connection pool is exhausted"},
	"network_issue":            {contract.L0NoFix, "connectivity / DNS / mTLS problems"},
	"disk_pressure":            {contract.L1Config, "disk or PVC full"},
	"traffic_spike":            {contract.L1Config, "a surge of incoming traffic is the main cause"},
	"config_drift": {contract.L1Config, "a live object was changed outside gitops (kubectl scale / edit / patch / set image) and no longer matches " +
		"what the repository declares; the repository is right. Only with a Drift line in k8s_state (the platform compares live and " +
		"declared state); the platform builds the fix (re-sync to the declared state)"},
	"bad_deployment": {contract.L3Code, "a new version of the code (a new image) introduced the fault (needs rollback / code fix); a configuration " +
		"change deployed through the repository is config_regression"},
	"graceful_termination_not_incident": {contract.L0NoFix, "normal termination (e.g. exit 143 SIGTERM), not a fault"},
	"unknown":                           {contract.L0NoFix, "evidence does not support any category"},
	// missing data (a report-only run, 2026-12-01: absent(http_requests_total{route=...}) alerts)
	"no_traffic": {contract.L0NoFix, "the target receives no requests, so request-based SLIs have no data; not a fault of the target " +
		"(a labeled counter appears only after its first request, and disappears on restart until the next one). Tell it by: up == 1 and the " +
		"target still exports its other metrics (scrape_samples_scraped > 0, or the same metric for other routes), AND the caller's outbound " +
		"metrics towards the target show ~0 requests (or the caller is idle). Fix, if any: the SLO / route definition or the caller"},
	"observability_gap": {contract.L2Spec, "the target does not export (or no longer exports) the metric the SLO / alert expects: " +
		"instrumentation missing, metric or label renamed, scrape config wrong. Tell it by: requests DO arrive (the caller's outbound metrics " +
		"towards the target > 0, or the target's own logs / other request metrics move) while the expected series stays absent, " +
		"or up == 0 / no scrape target at all, or a similar series exists under another name or label value"},
	// two-axis categories (internal/decide NewCategories; each is scored as a 1.1 category under the old labels)
	"runtime_config_value": {contract.L1Config, "the process runs, but a configuration value (timeout, interval, deadline, retry, pool size, " +
		"target address) makes it misbehave. Not a startup failure (crash_loop_bad_config)"},
	"config_regression": {contract.L1Config, "a configuration change (env, args, resources, probe, scheduling) deployed through the gitops " +
		"repository introduced the fault; the platform reverts that commit. A new code version is bad_deployment; a change made outside " +
		"the repository is config_drift"},
	"load_imbalance": {contract.L1Config, "total demand is normal but concentrated on a few replicas / partitions / keys (sticky routing, " +
		"one hot partition). Not a surge of total traffic (traffic_spike), not a factory API row lock (hotspot)"},
	"db_internal": {contract.L0NoFix, "the fault is inside the database: locks or long transactions, an exhausted sequence, a constraint, a " +
		"trigger, a database parameter. Report-only: a human changes the database"},
	"stray_object": {contract.L1Config, "an object the repository does not declare (a hand-made copy, a leftover workload / job / schedule) " +
		"causes the fault; deleting it cures it. Report-only: a human deletes it"},
	// rule categories (design §4.1), for factory APIs
	"hotspot":          {contract.L2Spec, "a factory API row is updated concurrently by many requests (row-lock hotspot)"},
	"hotspot-unneeded": {contract.L2Spec, "a factory API is marked 同时抢 but never skewed (bucketing unnecessary)"},
	"load-assumption":  {contract.L2Spec, "a factory API's load differs from the 负载 assumption of its spec"},
	"domain-gap":       {contract.L2Spec, "data contains a value outside the spec's mapping table"},
	"rule-gap":         {contract.L2Spec, "the database enforces a rule the design book does not state"},
	"external":         {contract.L0NoFix, "an external cause (several sites fail at once, provider status)"},
	"recovered":        {contract.L0NoFix, "the failure is over: the same job / workload has succeeded since (only a stale failed object keeps the alert firing)"},
}

// LayerOf returns the layer of a category, or false if it is not in the vocabulary.
func LayerOf(category string) (contract.Layer, bool) {
	c, ok := Categories[category]
	return c.Layer, ok
}

// CategoryNames: sorted vocabulary.
func CategoryNames() []string {
	out := make([]string, 0, len(Categories))
	for k := range Categories {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// opSpec: one allowed FixSpec op.
type opSpec struct {
	layer     contract.Layer
	fields    map[string]bool // allowed keys of Fields (nil = none)
	needsPath bool
	needsVal  bool
	needHuman []string // must appear in NeedsHuman
	// mitigation: the op is a mitigation (design §6.7): allowed only as a diagnosis's mitigation, never
	// as its fix. mitigationFields: the fields it takes as a mitigation (nil = fields).
	mitigationOnly   bool
	mitigation       bool
	mitigationFields map[string]bool
}

// FixOps: the allowlist of fix ops a model may propose, by plugin. Free-form diffs are never
// accepted: a FixSpec must name one of these ops with scalar values only.
var FixOps = map[string]map[string]opSpec{
	"gitops": { // L1, landed by remedy-fixer-gitops (internal/fixer/gitops: one environment's overlay / values file)
		"set-resources": {layer: contract.L1Config, fields: set("container", "limits.cpu", "limits.memory", "requests.cpu", "requests.memory",
			"limits.ephemeral-storage", "requests.ephemeral-storage"),
			// as a mitigation: only a larger memory limit (a leak / a spike gets time; the plugin refuses a decrease)
			mitigation: true, mitigationFields: set("container", "limits.memory")},
		"set-probe": {layer: contract.L1Config, fields: set("container", "probe", "path", "port", "initial_delay_seconds",
			"period_seconds", "timeout_seconds", "failure_threshold")},
		"set-replicas": {layer: contract.L1Config, needsVal: true},
		// restore one probe to its last different revision (the plugin renders the history; design §6.8)
		"restore-probe": {layer: contract.L1Config, fields: set("container", "probe")},
		// mitigations only (design §6.7). rollback: the platform fills from / to from the recent-change
		// context, a model never names versions. scale-out: replicas + by (1..10, bounded by the plugin).
		"rollback":  {layer: contract.L1Config, mitigationOnly: true, mitigation: true, fields: set("container")},
		"scale-out": {layer: contract.L1Config, mitigationOnly: true, mitigation: true, fields: set("by")},
	},
	"api-factory": { // L2, ops of the api-factory fixer
		"set":              {layer: contract.L2Spec, needsPath: true, needsVal: true},
		"append-example":   {layer: contract.L2Spec, fields: set("名前", "输入", "前提数据", "说明"), needHuman: policy.DefaultOps.NeedsHuman["api-factory/append-example"]}, // the safety gate's table
		"add-rule":         {layer: contract.L2Spec, fields: set("规则", "说明")},
		"add-domain-value": {layer: contract.L2Spec, fields: set("映射", "值", "说明")},
	},
	"issue": { // L3/L4: an issue for a human
		"open-issue": {layer: "", fields: set("title", "body")},
	},
}

func set(ks ...string) map[string]bool {
	m := map[string]bool{}
	for _, k := range ks {
		m[k] = true
	}
	return m
}

const maxFixString = 300

// ValidateFix checks a model-proposed FixSpec against the allowlist and the conclusion's layer.
// It returns a cleaned copy (File is never taken from a model: the context resolves it).
func ValidateFix(f contract.FixSpec, layer contract.Layer) (*contract.FixSpec, error) {
	if layer == contract.L0NoFix {
		return nil, fmt.Errorf("layer L0 takes no fix")
	}
	ops, ok := FixOps[f.Plugin]
	if !ok {
		return nil, fmt.Errorf("plugin %q not allowed", f.Plugin)
	}
	spec, ok := ops[f.Op]
	if !ok {
		return nil, fmt.Errorf("op %q not allowed for plugin %s", f.Op, f.Plugin)
	}
	if spec.mitigationOnly {
		return nil, fmt.Errorf("op %s/%s is a mitigation, not a fix: give it as \"mitigation\"", f.Plugin, f.Op)
	}
	if spec.layer != "" && spec.layer != layer {
		return nil, fmt.Errorf("op %s/%s is a %s fix, conclusion is %s", f.Plugin, f.Op, spec.layer, layer)
	}
	if f.Plugin == "issue" && layer != contract.L3Code && layer != contract.L4Factory {
		return nil, fmt.Errorf("issues are for L3/L4, conclusion is %s", layer)
	}
	if (layer == contract.L3Code || layer == contract.L4Factory) && f.Plugin != "issue" {
		return nil, fmt.Errorf("%s fixes are issues only", layer)
	}
	if spec.needsPath && strings.TrimSpace(f.Path) == "" {
		return nil, fmt.Errorf("op %s needs path", f.Op)
	}
	if !spec.needsPath && f.Path != "" {
		return nil, fmt.Errorf("op %s takes no path", f.Op)
	}
	if spec.needsVal && f.Value == nil {
		return nil, fmt.Errorf("op %s needs value", f.Op)
	}
	if !spec.needsVal && f.Value != nil {
		return nil, fmt.Errorf("op %s takes no value", f.Op)
	}
	if err := scalar(f.Value); err != nil {
		return nil, fmt.Errorf("value: %w", err)
	}
	if len(f.Path) > 100 {
		return nil, fmt.Errorf("path too long")
	}
	for k, v := range f.Fields {
		if !spec.fields[k] {
			return nil, fmt.Errorf("field %q not allowed for %s/%s", k, f.Plugin, f.Op)
		}
		if err := scalar(v); err != nil {
			return nil, fmt.Errorf("field %s: %w", k, err)
		}
	}
	out := f
	out.File = ""
	for _, h := range spec.needHuman {
		found := false
		for _, n := range out.NeedsHuman {
			found = found || n == h
		}
		if !found {
			out.NeedsHuman = append(out.NeedsHuman, h)
		}
	}
	return &out, nil
}

// scalar: only strings (short, single paragraph), numbers and booleans — no nested documents,
// which is where a free-form diff would hide.
func scalar(v any) error {
	switch t := v.(type) {
	case nil, bool, float64, int, int64:
		return nil
	case string:
		if len([]rune(t)) > maxFixString {
			return fmt.Errorf("string longer than %d", maxFixString)
		}
		if strings.Contains(t, "\n@@") || strings.HasPrefix(t, "---") || strings.HasPrefix(t, "diff ") {
			return fmt.Errorf("looks like a diff")
		}
		return nil
	}
	return fmt.Errorf("only scalars allowed, got %T", v)
}

// MitigationOps: "<plugin>/<op>" of every op allowed as a mitigation, sorted.
func MitigationOps() []string {
	var out []string
	for p, ops := range FixOps {
		for op, s := range ops {
			if s.mitigation {
				out = append(out, p+"/"+op)
			}
		}
	}
	sort.Strings(out)
	return out
}

// IsMitigationOp: plugin/op may be a mitigation.
func IsMitigationOp(plugin, op string) bool {
	s, ok := FixOps[plugin][op]
	return ok && s.mitigation
}

// ValidateMitigation checks a proposed mitigation against the allowlist. Mitigations are allowed
// whatever the root layer is — except L0 (an external cause: nothing of ours to mitigate) and no
// conclusion at all. Platform-owned fields (rollback's from / to) are dropped: the recent-change
// context fills them. It returns a cleaned copy.
func ValidateMitigation(f contract.FixSpec, layer contract.Layer) (*contract.FixSpec, error) {
	if layer == contract.L0NoFix || layer == "" {
		return nil, fmt.Errorf("no mitigation for layer %q", layer)
	}
	ops, ok := FixOps[f.Plugin]
	if !ok {
		return nil, fmt.Errorf("plugin %q not allowed", f.Plugin)
	}
	spec, ok := ops[f.Op]
	if !ok || !spec.mitigation {
		return nil, fmt.Errorf("op %s/%s is not a mitigation (allowed: %s)", f.Plugin, f.Op, strings.Join(MitigationOps(), ", "))
	}
	if f.Path != "" || f.Value != nil {
		return nil, fmt.Errorf("mitigation %s takes fields only", f.Op)
	}
	allowed := spec.mitigationFields
	if allowed == nil {
		allowed = spec.fields
	}
	out := contract.FixSpec{Plugin: f.Plugin, Op: f.Op, Fields: map[string]any{}}
	for k, v := range f.Fields {
		if f.Op == "rollback" && (k == "from" || k == "to") {
			continue // platform-owned: filled from the recent-change record
		}
		if !allowed[k] {
			return nil, fmt.Errorf("field %q not allowed for mitigation %s/%s", k, f.Plugin, f.Op)
		}
		if err := scalar(v); err != nil {
			return nil, fmt.Errorf("field %s: %w", k, err)
		}
		out.Fields[k] = v
	}
	switch f.Op {
	case "set-resources":
		if out.Fields["limits.memory"] == nil {
			return nil, fmt.Errorf("set-resources as a mitigation raises limits.memory only")
		}
	case "scale-out":
		n, ok := out.Fields["by"].(float64)
		if !ok || n != float64(int(n)) || n < 1 || n > 10 {
			return nil, fmt.Errorf("scale-out needs fields.by, an integer 1..10")
		}
	}
	return &out, nil
}
