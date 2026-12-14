package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/diffdx"
	"github.com/MIERAI/remedy-platform/internal/source/toolreplay"
)

func init() {
	register("cobench-diffdx", "只跑鉴别诊断树(不调模型): 在 Cloud-OpsBench 格式的案例上看树能下多少结论、下的结论对不对 (--bench ROOT --cases LIST [--trees DIR] [--out FILE] [--facts DIR])", runCobenchDiffdx)
}

// replayKubectl: diffdx.Kubectl over the recorded tool outputs (platform-side reads; the model is not involved).
type replayKubectl struct {
	src *toolreplay.Source
	ns  string
}

func (r replayKubectl) Get(kind string, wide, labels bool) string {
	a := map[string]any{"resource_type": kind, "name": "", "namespace": r.ns}
	if wide {
		a["output_wide"] = true
	}
	if labels {
		a["show_labels"] = true
	}
	out, _ := r.src.Peek("GetResources", a)
	return out
}

func (r replayKubectl) Describe(kind, name string) string {
	out, _ := r.src.Peek("DescribeResource", map[string]any{"resource_type": kind, "name": name, "namespace": r.ns})
	return out
}

func (r replayKubectl) Manifest(app string) string {
	out, err := r.src.Peek("GetAppYAML", map[string]any{"app_name": app})
	if err != nil {
		return ""
	}
	return out
}

func (r replayKubectl) Component(node, component string) string {
	out, err := r.src.NodeServiceStatus(node, component)
	if err != nil {
		return ""
	}
	return out
}

// cobenchFacts: the differential's facts of one case: the kubectl reads, the anomaly alerts and the error logs, the
// connection-error signal of those texts.
func cobenchFacts(src *toolreplay.Source, ns string) diffdx.Facts {
	k := replayKubectl{src, ns}
	f := diffdx.Collect(k, ns, diffdx.Limits{})
	if cobenchConnErrors(src, ns) {
		f.Signals = append(f.Signals, diffdx.SigConnErrors)
	}
	if out, err := src.Peek("GetAlerts", nil); err == nil {
		var a struct {
			Alerts []struct {
				Type     string   `json:"type"`
				Name     string   `json:"name"`
				Evidence []string `json:"evidence"`
				RawError string   `json:"raw_error"`
				Entry    string   `json:"entry_service"`
			} `json:"alerts"`
		}
		if json.Unmarshal([]byte(out), &a) == nil {
			for _, al := range a.Alerts {
				for _, e := range al.Evidence {
					head, _, _ := strings.Cut(e, "|")
					f.Anomaly = append(f.Anomaly, diffdx.Anomaly{Kind: al.Type, Name: al.Name, Head: strings.TrimSpace(head)})
				}
				if al.RawError != "" {
					f.Texts = append(f.Texts, diffdx.Text{From: "alert:" + al.Entry, Text: al.RawError})
				}
			}
		}
	}
	for i, w := range f.Workloads {
		if i >= cobenchMaxServices {
			break
		}
		out, err := src.Peek("GetErrorLogs", map[string]any{"service_name": w.Name, "namespace": ns})
		if err != nil {
			continue
		}
		var l struct {
			Patterns []struct {
				Sample string `json:"sample"`
			} `json:"patterns"`
		}
		if json.Unmarshal([]byte(out), &l) != nil {
			continue
		}
		for _, p := range l.Patterns {
			f.Texts = append(f.Texts, diffdx.Text{From: w.Name, Text: p.Sample})
		}
	}
	return f
}

// diffdxBenchCause: a candidate as the benchmark's root-cause id (the runner's table, never the platform's). A
// candidate whose benchmark id depends on the culprit (which component) is resolved in benchCause.
var diffdxBenchCause = map[string]string{
	"registry_dns_failure": "image_registry_dns_failure", "pull_credentials_missing": "missing_image_pull_secret",
	"wrong_image_reference": "incorrect_image_reference",
	"quota_cpu":             "namespace_cpu_quota_exceeded", "quota_memory": "namespace_memory_quota_exceeded",
	"quota_pods": "namespace_pod_quota_exceeded", "quota_services": "namespace_service_quota_exceeded",
	"quota_storage": "namespace_storage_quota_exceeded", "service_account_missing": "missing_service_account",
	"node_cordoned": "node_cordon_mismatch", "node_selector_mismatch": "node_selector_mismatch",
	"node_affinity_mismatch": "node_affinity_mismatch", "taint_not_tolerated": "taint_toleration_mismatch",
	"pod_anti_affinity": "pod_anti_affinity_conflict", "insufficient_cpu": "cpu_capacity_mismatch",
	"insufficient_memory": "memory_capacity_mismatch",
	"claim_storage_class": "pvc_storage_class_mismatch", "claim_volume_taken": "pv_binding_occupied",
	"claim_access_mode": "pvc_access_mode_mismatch", "claim_capacity": "pvc_capacity_mismatch",
	"claim_selector": "pvc_selector_mismatch",
	"liveness_port":  "liveness_probe_incorrect_port", "liveness_protocol": "liveness_probe_incorrect_protocol",
	"liveness_timing": "liveness_probe_incorrect_timing", "readiness_port": "readiness_probe_incorrect_port",
	"readiness_protocol": "readiness_probe_incorrect_protocol", "memory_limit_too_low": "container_memory_limit_too_low",
	"volume_permission_denied":  "volume_mount_permission_denied",
	"service_selector_mismatch": "service_selector_mismatch", "service_target_port": "service_port_mapping_mismatch",
	"service_protocol": "service_protocol_mismatch", "env_address_wrong": "service_env_var_address_mismatch",
	"file_write_surge": "code_excessive_file_writes", "file_read_surge": "code_excessive_file_reads",
	"node_packet_loss": "node_network_packet_loss",
}

func benchCause(c *diffdx.Conclusion) string {
	if c.Tree == "node" {
		comp := c.Candidate
		return map[string]string{"kubelet_down": "kubelet_unavailable", "container_runtime_down": "containerd_unavailable",
			"kube_proxy_down": "kube_proxy_unavailable", "scheduler_down": "kube_scheduler_unavailable"}[comp]
	}
	return diffdxBenchCause[c.Candidate]
}

type diffdxRow struct {
	ID         string            `json:"id"`
	Category   string            `json:"category"`
	Truth      map[string]string `json:"truth"`
	Named      bool              `json:"named"`
	Candidate  string            `json:"candidate,omitempty"`
	Cause      string            `json:"bench_root_cause,omitempty"`
	Object     string            `json:"bench_object,omitempty"`
	CauseOK    bool              `json:"cause_ok"`
	ObjectOK   bool              `json:"object_ok"`
	Abstain    string            `json:"abstain,omitempty"`
	Reasons    []string          `json:"reasons,omitempty"`
	Trees      []diffdx.Outcome  `json:"trees,omitempty"`
	TreeErrors int               `json:"tree_errors,omitempty"`
}

func runCobenchDiffdx(args []string) error {
	fs := flag.NewFlagSet("cobench-diffdx", flag.ContinueOnError)
	bench := fs.String("bench", "", "Cloud-OpsBench 根目录(含 benchmark/)")
	cases := fs.String("cases", "", "案例列表文件, 每行 <system>/<category>/<id>")
	trees := fs.String("trees", "", "鉴别诊断树目录(空 = 内置)")
	out := fs.String("out", "", "逐题结果 JSON(可选)")
	factsDir := fs.String("facts", "", "把每题读到的事实写到这个目录(可选, 排查用)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *bench == "" || *cases == "" {
		return errors.New("usage: remedy cobench-diffdx --bench ROOT --cases LIST [--trees DIR] [--out FILE] [--facts DIR]")
	}
	set, err := loadTrees(*trees)
	if err != nil {
		return err
	}
	lb, err := os.ReadFile(*cases)
	if err != nil {
		return err
	}
	type agg struct{ n, named, cause, object, joint int }
	byCat, byType := map[string]*agg{}, map[string]*agg{}
	var all agg
	var rows []diffdxRow
	for _, id := range strings.Fields(string(lb)) {
		dir := filepath.Join(*bench, "benchmark", filepath.FromSlash(id))
		var meta struct {
			Namespace string            `json:"namespace"`
			Result    map[string]string `json:"result"`
		}
		b, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
		if err == nil {
			err = json.Unmarshal(b, &meta)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", id, err)
		}
		src, err := toolreplay.Load(dir, meta.Namespace)
		if err != nil {
			return fmt.Errorf("%s: %w", id, err)
		}
		f := cobenchFacts(src, meta.Namespace) // the platform's reads only: metadata (the answer) is read by this runner
		if *factsDir != "" {
			js, _ := json.MarshalIndent(f, "", "  ")
			_ = os.MkdirAll(*factsDir, 0o755)
			_ = os.WriteFile(filepath.Join(*factsDir, strings.ReplaceAll(id, "/", "_")+".json"), append(js, '\n'), 0o644)
		}
		res := set.Evaluate(f)
		r := diffdxRow{ID: id, Category: strings.Split(id, "/")[1], Truth: meta.Result, Abstain: res.Abstain, Reasons: res.Reasons, Trees: entered(res.Trees)}
		for _, o := range res.Trees {
			if o.Error != "" {
				r.TreeErrors++
			}
		}
		if c := res.Conclusion; c != nil {
			r.Named, r.Candidate = true, c.Tree+"/"+c.Candidate
			r.Cause, r.Object = benchCause(c), culpritToBench(c.Culprit)
			r.CauseOK = norm(r.Cause) == norm(meta.Result["root_cause"])
			r.ObjectOK = norm(r.Object) == norm(meta.Result["fault_object"])
		}
		rows = append(rows, r)
		for _, a := range []*agg{&all, get(byCat, r.Category), get(byType, meta.Result["root_cause"])} {
			a.n++
			if r.Named {
				a.named++
				if r.CauseOK {
					a.cause++
				}
				if r.ObjectOK {
					a.object++
				}
				if r.CauseOK && r.ObjectOK {
					a.joint++
				}
			}
		}
	}
	line := func(k string, a *agg) {
		fmt.Printf("%-36s %4d  named %4d (cov %3.0f%%)  joint-right %4d (prec %3.0f%%)  cause-right %4d  object-right %4d  wrong %d\n",
			k, a.n, a.named, pct(a.named, a.n), a.joint, pct(a.joint, a.named), a.cause, a.object, a.named-a.joint)
	}
	line("ALL", &all)
	fmt.Println("\nby category:")
	for _, k := range sortedKeys(byCat) {
		line(k, byCat[k])
	}
	fmt.Println("\nby root-cause type:")
	for _, k := range sortedKeys(byType) {
		line(k, byType[k])
	}
	fmt.Println("\nwrong conclusions:")
	for _, r := range rows {
		if r.Named && (!r.CauseOK || !r.ObjectOK) {
			fmt.Printf("  %s truth %s %s → %s %s %s\n", r.ID, r.Truth["root_cause"], r.Truth["fault_object"], r.Candidate, r.Cause, r.Object)
		}
	}
	if *out != "" {
		js, _ := json.MarshalIndent(rows, "", "  ")
		return os.WriteFile(*out, append(js, '\n'), 0o644)
	}
	return nil
}

// cobenchMaxServices: error-log reads per case (the first workloads listed).
const cobenchMaxServices = 15

// cobenchConnErrors: some error text of the case is a connection failure: an alert's raw error, or an error-log
// sample of one of the first cobenchMaxServices deployments.
func cobenchConnErrors(src *toolreplay.Source, ns string) bool {
	if out, err := src.Peek("GetAlerts", nil); err == nil {
		var a struct {
			Alerts []struct {
				RawError string `json:"raw_error"`
			} `json:"alerts"`
		}
		if json.Unmarshal([]byte(out), &a) == nil {
			for _, al := range a.Alerts {
				if al.RawError != "" && diffdx.ConnError(al.RawError) {
					return true
				}
			}
		}
	}
	deps, _ := src.Peek("GetResources", map[string]any{"resource_type": "deployments", "name": "", "namespace": ns})
	for i, d := range diffdx.Table(deps) {
		if i >= cobenchMaxServices {
			break
		}
		out, err := src.Peek("GetErrorLogs", map[string]any{"service_name": d["NAME"], "namespace": ns})
		if err != nil {
			continue
		}
		var l struct {
			Patterns []struct {
				Sample string `json:"sample"`
			} `json:"patterns"`
		}
		if json.Unmarshal([]byte(out), &l) != nil {
			continue
		}
		for _, p := range l.Patterns {
			if diffdx.ConnError(p.Sample) {
				return true
			}
		}
	}
	return false
}

// culpritToBench: the platform's culprit_object as the benchmark's object (format only: Kind/ns/name → app/name,
// node/name, namespace/ns).
func culpritToBench(c string) string {
	parts := strings.Split(c, "/")
	if len(parts) != 3 {
		return ""
	}
	kind, ns, name := strings.ToLower(parts[0]), parts[1], parts[2]
	switch kind {
	case "node":
		return "node/" + name
	case "namespace":
		return "namespace/" + name
	case "resourcequota", "limitrange":
		return "namespace/" + ns
	case "deployment", "statefulset", "service", "pod", "replicaset", "serviceaccount", "persistentvolumeclaim", "configmap", "secret", "daemonset":
		n := name
		if kind == "pod" || kind == "replicaset" {
			// pod / replicaset names carry hash suffixes; keep the workload part
			f := strings.Split(n, "-")
			if kind == "pod" && len(f) > 2 {
				n = strings.Join(f[:len(f)-2], "-")
			} else if len(f) > 1 {
				n = strings.Join(f[:len(f)-1], "-")
			}
		}
		return "app/" + n
	}
	return ""
}

func norm(s string) string { return strings.Join(strings.Fields(strings.ToLower(s)), " ") }

func get[T any](m map[string]*T, k string) *T {
	if m[k] == nil {
		m[k] = new(T)
	}
	return m[k]
}

func pct(a, n int) float64 {
	if n == 0 {
		return 0
	}
	return 100 * float64(a) / float64(n)
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func loadTrees(dir string) (*diffdx.Set, error) {
	if dir == "" {
		return diffdx.LoadBuiltin()
	}
	return diffdx.LoadDir(dir)
}

func entered(os []diffdx.Outcome) []diffdx.Outcome {
	var out []diffdx.Outcome
	for _, o := range os {
		if o.Entered || o.Error != "" {
			out = append(out, o)
		}
	}
	return out
}
