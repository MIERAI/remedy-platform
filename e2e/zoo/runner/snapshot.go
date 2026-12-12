package main

// Frozen evidence (2026-12-12, README「回放」): at the first SLO alert of a live scenario (ZOO_SNAPSHOT=on) the runner
// freezes what the AI's evidence sources would answer: the Kubernetes objects (every kind the `kube` source can be asked
// for, cluster-wide, Secrets never), the container logs, and the database's fixed query results. A replay then answers
// the sources from this snapshot instead of the cluster: a `kubectl` and a `psql` that read the snapshot (fakekubectl /
// fakepsql below), so the AI's own queries work in a replay as they did live, and a replay run costs model calls only.
//
//	<scenario>/snapshot/kube/<kind>.json      `kubectl get <kind> -A -o json` (a kind the cluster lacks: no file)
//	<scenario>/snapshot/logs/<ns>/<pod>/<container>[.prev].log
//	<scenario>/snapshot/pg/<query>.out        the fixed queries of source/pgobserve, as psql printed them
//	<scenario>/snapshot/meta.json
//
// What a replay cannot answer: a free SQL statement (no database snapshot yet: the fake psql says so, and the run records
// it), anything that changes with time after the snapshot, and any write.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/source/pgobserve"
)

func snapshotOn() bool { return strings.TrimSpace(os.Getenv("ZOO_SNAPSHOT")) == "on" }

// snapshotKinds: what is frozen. Namespaced and cluster-scoped kinds, all read with -A. No Secrets.
var snapshotKinds = []string{"pods", "deployments", "replicasets", "statefulsets", "daemonsets", "services", "endpoints", "networkpolicies",
	"events", "jobs", "cronjobs", "configmaps", "resourcequotas", "horizontalpodautoscalers", "poddisruptionbudgets", "ingresses",
	"persistentvolumeclaims", "nodes", "namespaces", "persistentvolumes", "storageclasses", "serviceaccounts",
	"validatingwebhookconfigurations.admissionregistration.k8s.io", "mutatingwebhookconfigurations.admissionregistration.k8s.io",
	"validatingadmissionpolicies.admissionregistration.k8s.io", "validatingadmissionpolicybindings.admissionregistration.k8s.io",
	"podchaos.chaos-mesh.org", "networkchaos.chaos-mesh.org", "stresschaos.chaos-mesh.org", "iochaos.chaos-mesh.org", "timechaos.chaos-mesh.org"}

type snapshotMeta struct {
	TakenAt  time.Time `json:"taken_at"`
	Lane     string    `json:"lane_namespace"`
	Kinds    []string  `json:"kinds"`
	Missing  []string  `json:"kinds_missing,omitempty"`
	LogFiles int       `json:"log_files"`
	PGQuery  []string  `json:"pg_queries,omitempty"`
	PGErr    string    `json:"pg_error,omitempty"`
}

// takeSnapshot: freeze the evidence sources' state. Never fails the scenario: a part that cannot be frozen is left out and
// named in meta.json.
func (r *runner) takeSnapshot(ctx context.Context, dir string) {
	root := filepath.Join(dir, "snapshot")
	_ = os.MkdirAll(filepath.Join(root, "kube"), 0o755)
	m := snapshotMeta{TakenAt: time.Now().UTC(), Lane: r.ns}
	for _, k := range snapshotKinds {
		out, err := r.kubectl(ctx, "get", k, "-A", "-o", "json")
		if err != nil || !strings.Contains(out, `"items"`) {
			m.Missing = append(m.Missing, k)
			continue
		}
		if os.WriteFile(filepath.Join(root, "kube", k+".json"), []byte(out), 0o644) == nil {
			m.Kinds = append(m.Kinds, k)
		}
	}
	// logs: every container of every pod of the lane (and of the monitoring-free namespaces the scenario touches is not needed)
	pods, _ := r.kubectl(ctx, "-n", r.ns, "get", "pods", "-o", "jsonpath={range .items[*]}{.metadata.name}{\"|\"}{range .spec.containers[*]}{.name}{\",\"}{end}{\"\\n\"}{end}")
	for _, line := range strings.Split(pods, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), "|", 2)
		if len(parts) != 2 || parts[0] == "" {
			continue
		}
		for _, c := range strings.Split(strings.Trim(parts[1], ","), ",") {
			if c == "" {
				continue
			}
			for _, prev := range []bool{false, true} {
				args := []string{"logs", "-n", r.ns, parts[0], "-c", c, "--tail=200"}
				name := c + ".log"
				if prev {
					args, name = append(args, "--previous"), c+".prev.log"
				}
				out, err := r.kubectl(ctx, args...)
				if err != nil || strings.TrimSpace(out) == "" {
					continue
				}
				d := filepath.Join(root, "logs", r.ns, parts[0])
				_ = os.MkdirAll(d, 0o755)
				if os.WriteFile(filepath.Join(d, name), []byte(out), 0o644) == nil {
					m.LogFiles++
				}
			}
		}
	}
	// database: the fixed queries (the same ones source/pgobserve runs)
	_ = os.MkdirAll(filepath.Join(root, "pg"), 0o755)
	names := make([]string, 0, len(pgobserve.Queries))
	for n := range pgobserve.Queries {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		out, err := r.kubectl(ctx, "-n", r.ns, "exec", "deploy/postgres", "--", "env", "PGOPTIONS="+pgobserve.SessionOptions,
			"psql", "-U", "app", "-d", "app", "-X", "-A", "-t", "-F", "|", "-c", pgobserve.Queries[n])
		if err != nil {
			m.PGErr = err.Error()
			continue
		}
		if os.WriteFile(filepath.Join(root, "pg", n+".out"), []byte(out), 0o644) == nil {
			m.PGQuery = append(m.PGQuery, n)
		}
	}
	b, _ := json.MarshalIndent(m, "", " ")
	_ = os.WriteFile(filepath.Join(root, "meta.json"), b, 0o644)
}

// ------------------------------------------------------------------ the fake commands (replay)

// fakeKubectl answers `kubectl get <kind> [-n ns | -A] -o json` and `kubectl logs ...` from a snapshot. Global flags the
// sources add (--kubeconfig, --context, --request-timeout) are ignored. Returns the exit code.
func fakeKubectl(snap string, args []string, out, errOut io.Writer) int {
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--kubeconfig" || a == "--context" || a == "--request-timeout":
			i++
		case strings.HasPrefix(a, "--request-timeout"), strings.HasPrefix(a, "--kubeconfig="), strings.HasPrefix(a, "--context="):
		default:
			rest = append(rest, a)
		}
	}
	if len(rest) == 0 {
		fmt.Fprintln(errOut, "fake kubectl: no command")
		return 1
	}
	switch rest[0] {
	case "get":
		return fakeGet(snap, rest[1:], out, errOut)
	case "logs":
		return fakeLogs(snap, rest[1:], out, errOut)
	}
	fmt.Fprintf(errOut, "fake kubectl: %q is not available in a replay (read-only snapshot: get, logs)\n", rest[0])
	return 1
}

func fakeGet(snap string, args []string, out, errOut io.Writer) int {
	var kind, ns string
	all := false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-n" || a == "--namespace":
			if i+1 < len(args) {
				ns = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--namespace="):
			ns = strings.TrimPrefix(a, "--namespace=")
		case a == "-A" || a == "--all-namespaces":
			all = true
		case a == "-o" || a == "--output":
			i++
		case strings.HasPrefix(a, "-"):
		case kind == "":
			kind = a
		}
	}
	if kind == "" {
		fmt.Fprintln(errOut, "fake kubectl: get what?")
		return 1
	}
	b, err := os.ReadFile(filepath.Join(snap, "kube", kind+".json"))
	if err != nil {
		fmt.Fprintf(errOut, "error: the server doesn't have a resource type %q (not in the snapshot)\n", kind)
		return 1
	}
	if all || ns == "" {
		_, _ = out.Write(b)
		return 0
	}
	var list struct {
		APIVersion string           `json:"apiVersion"`
		Kind       string           `json:"kind"`
		Items      []map[string]any `json:"items"`
	}
	if json.Unmarshal(b, &list) != nil {
		fmt.Fprintln(errOut, "fake kubectl: the snapshot file is not a list")
		return 1
	}
	namespaced, kept := false, list.Items[:0:0]
	for _, it := range list.Items {
		md, _ := it["metadata"].(map[string]any)
		n, has := md["namespace"].(string)
		namespaced = namespaced || has
		if has && n == ns {
			kept = append(kept, it)
		}
	}
	if namespaced { // a cluster-scoped kind ignores -n, as kubectl does
		list.Items = kept
	}
	enc := json.NewEncoder(out)
	_ = enc.Encode(list)
	return 0
}

func fakeLogs(snap string, args []string, out, errOut io.Writer) int {
	var ns, pod, container string
	tail, prev := 0, false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-n":
			ns = args[i+1]
			i++
		case a == "-c":
			container = args[i+1]
			i++
		case strings.HasPrefix(a, "--tail="):
			tail, _ = strconv.Atoi(strings.TrimPrefix(a, "--tail="))
		case a == "--previous":
			prev = true
		case strings.HasPrefix(a, "-"):
		case pod == "":
			pod = a
		}
	}
	name := container + ".log"
	if prev {
		name = container + ".prev.log"
	}
	f, err := os.Open(filepath.Join(snap, "logs", ns, pod, name))
	if err != nil {
		fmt.Fprintf(errOut, "Error from server (NotFound): no log of %s/%s %s in the snapshot\n", ns, pod, container)
		return 1
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if tail > 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	for _, l := range lines {
		fmt.Fprintln(out, l)
	}
	return 0
}

// fakePsql answers the fixed database queries from the snapshot (`-c <sql>`); a free statement is refused, said plainly.
func fakePsql(snap string, args []string, out, errOut io.Writer) int {
	sql := ""
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-c" {
			sql = args[i+1]
		}
	}
	for name, q := range pgobserve.Queries {
		if q == sql {
			b, err := os.ReadFile(filepath.Join(snap, "pg", name+".out"))
			if err != nil {
				fmt.Fprintf(errOut, "ERROR: the snapshot has no result of the fixed query %q\n", name)
				return 1
			}
			_, _ = out.Write(b)
			return 0
		}
	}
	fmt.Fprintln(errOut, "ERROR: a replay has no database snapshot for free statements (replay gap); use pg:activity, pg:blocking or pg:idle_in_tx")
	return 1
}

// writeFakeBins: shell wrappers in dir for the replayed remedy (kubectl / psql) that call this binary's fake commands.
func writeFakeBins(dir, self, snap string) (kubectl, psql string, err error) {
	for name, sub := range map[string]string{"kubectl": "fakekubectl", "psql": "fakepsql"} {
		p := filepath.Join(dir, "fakebin", name)
		if err = os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return
		}
		body := fmt.Sprintf("#!/bin/sh\nexec %q %s %q \"$@\"\n", self, sub, snap)
		if err = os.WriteFile(p, []byte(body), 0o755); err != nil {
			return
		}
		if name == "kubectl" {
			kubectl = p
		} else {
			psql = p
		}
	}
	return
}

// fakeMain: `runner fakekubectl|fakepsql <snapshot dir> args...` (the wrappers above).
func fakeMain(args []string) (int, bool) {
	if len(args) < 3 || (args[0] != "fakekubectl" && args[0] != "fakepsql") {
		return 0, false
	}
	if args[0] == "fakekubectl" {
		return fakeKubectl(args[1], args[2:], os.Stdout, os.Stderr), true
	}
	return fakePsql(args[1], args[2:], os.Stdout, os.Stderr), true
}
