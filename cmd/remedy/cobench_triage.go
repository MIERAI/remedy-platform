package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/domain"
	"github.com/MIERAI/remedy-platform/internal/source/toolreplay"
)

func init() {
	register("cobench-triage", "只跑领域分诊(不调模型): 在 Cloud-OpsBench 格式的案例上看分诊结果和案例类别对不对 (--bench ROOT --cases LIST [--out FILE])", runCobenchTriage)
}

// Bounds of the triage's first look (platform-side reads of the recorded tools; no model).
const (
	triageMaxDescribe = 12 // describe calls for unhealthy pods / short replica sets
	triageMaxServices = 15 // error-log reads
)

var reAnomalyErrors = regexp.MustCompile(`(?i)error|availability|success rate`)

// cobenchSignals: the triage's first look at one case through the replay (what a platform reading the cluster would
// see before the model starts): the namespace's pods, workloads, replica sets, quotas and endpoints, the nodes and
// their components, the events of what is unhealthy now, the anomaly alerts and the error logs. Events of objects
// that are healthy now (a FailedCreate followed by a successful create, a probe failure of a pod that is ready) are
// history, not read.
func cobenchSignals(src *toolreplay.Source, ns string) domain.Signals {
	sig := domain.Signals{}
	get := func(kind string, extra map[string]any) string {
		a := map[string]any{"resource_type": kind, "name": "", "namespace": ns}
		for k, v := range extra {
			a[k] = v
		}
		out, _ := src.Peek("GetResources", a)
		return out
	}
	describes := 0
	describe := func(kind, name string) string {
		if describes >= triageMaxDescribe {
			return ""
		}
		describes++
		out, _ := src.Peek("DescribeResource", map[string]any{"resource_type": kind, "name": name, "namespace": ns})
		return out
	}
	warnings := func(what, text string) (n int, scheduled bool) {
		for _, e := range domain.Events(text) {
			if e.Reason == "Scheduled" || e.Reason == "FailedScheduling" {
				scheduled = true
			}
			for _, s := range domain.EventSignals(e) {
				sig.Add(s, what+": "+e.Reason+" "+e.Message)
				n++
			}
		}
		return n, scheduled
	}

	// pods
	for _, p := range domain.Table(get("pods", nil)) {
		if !domain.PodUnhealthy(p) {
			continue
		}
		what := "pod " + p["NAME"] + " " + p["STATUS"] + " " + p["READY"]
		if s := domain.PodStatusSignal(p); s != "" {
			sig.Add(s, what)
		}
		d := describe("pods", p["NAME"])
		_, scheduled := warnings("pod "+p["NAME"], d)
		node := domain.DescribeField(d, "Node")
		if d != "" && p["STATUS"] == "Pending" && (node == "" || node == "<none>") && !scheduled {
			sig.Add(domain.SigUnassigned, what+" (no node, no scheduling event)")
		}
	}
	// workloads short of replicas: the replica sets that cannot create their pods
	short := map[string]bool{}
	for _, d := range domain.Table(get("deployments", nil)) {
		if a, b, ok := domain.Ratio(d["READY"]); ok && a < b {
			short[d["NAME"]] = true
		}
	}
	for _, rs := range domain.Table(get("replicasets", nil)) {
		dep := rs["NAME"]
		if i := strings.LastIndex(dep, "-"); i > 0 {
			dep = dep[:i]
		}
		if !short[dep] || rs["DESIRED"] == "" || rs["DESIRED"] == "0" || rs["CURRENT"] == rs["DESIRED"] {
			continue
		}
		warnings("replicaset "+rs["NAME"], describe("replicasets", rs["NAME"]))
	}
	// quotas used up
	for _, q := range domain.Table(get("resourcequota", nil)) {
		for _, col := range []string{"REQUEST", "LIMIT"} {
			for _, part := range strings.Split(q[col], ",") {
				k, v, ok := strings.Cut(strings.TrimSpace(part), ":")
				if !ok {
					continue
				}
				used, hard, found := strings.Cut(strings.TrimSpace(v), "/")
				if found && used != "" && used == hard {
					sig.Add(domain.SigQuotaFull, "resourcequota "+q["NAME"]+" "+strings.TrimSpace(k)+" "+strings.TrimSpace(v))
				}
			}
		}
	}
	// Services without endpoints
	for _, e := range domain.Table(get("endpoints", nil)) {
		if e["ENDPOINTS"] == "<none>" || e["ENDPOINTS"] == "" {
			sig.Add(domain.SigNoEndpoints, "endpoints "+e["NAME"]+" <none>")
		}
	}
	// nodes and their components
	rows, _ := src.NodeRows()
	for _, n := range rows {
		if domain.NodeSignal(domain.Row{"STATUS": n.Status}) != "" {
			sig.Add(domain.SigNodeNotReady, "node "+n.Name+" "+n.Status)
		}
		comps := []string{"kubelet", "containerd", "kube-proxy"}
		if strings.Contains(n.Roles, "master") || strings.Contains(n.Roles, "control-plane") {
			comps = append(comps, "kube-scheduler")
		}
		for _, c := range comps {
			st, err := src.NodeServiceStatus(n.Name, c)
			if err != nil || !strings.Contains(st, "Active:") {
				continue // unknown is not down
			}
			if active := activeLine(st); !strings.HasPrefix(active, "active (running)") {
				sig.Add(domain.SigComponentDown, c+" on "+n.Name+": "+active)
			}
		}
	}
	// anomaly alerts
	if out, err := src.Peek("GetAlerts", nil); err == nil {
		var a struct {
			Alerts []struct {
				Name     string   `json:"name"`
				Evidence []string `json:"evidence"`
				RawError string   `json:"raw_error"`
			} `json:"alerts"`
		}
		if json.Unmarshal([]byte(out), &a) == nil {
			for _, al := range a.Alerts {
				for _, e := range al.Evidence {
					head, _, _ := strings.Cut(e, "|")
					if s := domain.AnomalySignal(head); s != "" {
						sig.Add(s, al.Name+": "+head)
					} else if reAnomalyErrors.MatchString(head) {
						sig.Add(domain.SigRequestErrors, al.Name+": "+head)
					}
				}
				if al.RawError != "" {
					sig.Add(domain.TextSignal(al.RawError), "alert: "+al.RawError)
				}
			}
		}
	}
	// error logs of the workloads
	n := 0
	for _, d := range domain.Table(get("deployments", nil)) {
		if n >= triageMaxServices {
			break
		}
		n++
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
			sig.Add(domain.TextSignal(p.Sample), d["NAME"]+" log: "+p.Sample)
		}
	}
	return sig
}

func activeLine(status string) string {
	for _, l := range strings.Split(status, "\n") {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "Active:") {
			return strings.TrimSpace(strings.TrimPrefix(t, "Active:"))
		}
	}
	return ""
}

// categoryDomain: the domain a Cloud-OpsBench category belongs to (the triage's expected answer; the runner's, never
// the platform's).
var categoryDomain = map[string]string{
	"infrastructure": domain.Node, "startup": domain.Image, "scheduling": domain.Scheduling, "admission": domain.Admission,
	"codedefect": domain.App, "runtime": domain.App, "performance": domain.Network, "service": domain.Network,
}

type triageRow struct {
	ID       string        `json:"id"`
	Category string        `json:"category"`
	Type     string        `json:"type"`
	Want     string        `json:"want"`
	Triage   domain.Result `json:"triage"`
	Top1     bool          `json:"top1"`
	Top2     bool          `json:"top2"`
}

func runCobenchTriage(args []string) error {
	fs := flag.NewFlagSet("cobench-triage", flag.ContinueOnError)
	bench := fs.String("bench", "", "Cloud-OpsBench 根目录(含 benchmark/)")
	cases := fs.String("cases", "", "案例列表文件, 每行 <system>/<category>/<id>")
	out := fs.String("out", "", "逐题结果 JSON(可选)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *bench == "" || *cases == "" {
		return errors.New("usage: remedy cobench-triage --bench ROOT --cases LIST [--out FILE]")
	}
	lb, err := os.ReadFile(*cases)
	if err != nil {
		return err
	}
	var rows []triageRow
	type agg struct{ n, top1, top2, unknown int }
	byCat, byType := map[string]*agg{}, map[string]*agg{}
	var all agg
	conf := map[string]map[string]int{} // want → first domain → n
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
		parts := strings.Split(id, "/")
		cat := parts[1]
		r := triageRow{ID: id, Category: cat, Type: meta.Result["root_cause"], Want: categoryDomain[cat], Triage: domain.Triage(cobenchSignals(src, meta.Namespace))}
		r.Top1 = len(r.Triage.Domains) > 0 && r.Triage.Domains[0] == r.Want
		r.Top2 = r.Triage.Has(r.Want)
		rows = append(rows, r)
		for _, a := range []*agg{&all, get(byCat, cat), get(byType, r.Type)} {
			a.n++
			if r.Top1 {
				a.top1++
			}
			if r.Top2 {
				a.top2++
			}
			if r.Triage.Unknown() {
				a.unknown++
			}
		}
		first := "unknown"
		if !r.Triage.Unknown() {
			first = r.Triage.Domains[0]
		}
		if conf[r.Want] == nil {
			conf[r.Want] = map[string]int{}
		}
		conf[r.Want][first]++
	}
	line := func(k string, a *agg) {
		fmt.Printf("%-36s %4d  top1 %4d (%3.0f%%)  top2 %4d (%3.0f%%)  unknown %d\n", k, a.n, a.top1, pct(a.top1, a.n), a.top2, pct(a.top2, a.n), a.unknown)
	}
	line("ALL", &all)
	fmt.Println("\nby category (expected domain):")
	for _, k := range sortedKeys(byCat) {
		line(k+" ("+categoryDomain[k]+")", byCat[k])
	}
	fmt.Println("\nby root-cause type:")
	for _, k := range sortedKeys(byType) {
		line(k, byType[k])
	}
	fmt.Println("\nexpected domain → first domain:")
	for _, w := range sortedKeys(conf) {
		var ps []string
		for _, f := range sortedKeys(conf[w]) {
			ps = append(ps, fmt.Sprintf("%s %d", f, conf[w][f]))
		}
		fmt.Printf("  %-11s %s\n", w, strings.Join(ps, ", "))
	}
	if *out != "" {
		js, _ := json.MarshalIndent(rows, "", "  ")
		return os.WriteFile(*out, append(js, '\n'), 0o644)
	}
	return nil
}
