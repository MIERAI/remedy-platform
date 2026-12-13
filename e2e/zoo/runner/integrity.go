package main

// Cluster integrity (2026-12-12). The clean gate and the clean stamp (clean.go, stamp.go) look at one lane's namespace.
// An agent that is given the tools a person has (the AI toolbox experiments) can also change what is outside it: the
// monitoring stack and its alert rules, Chaos Mesh, the other lane, cluster-scoped objects (RBAC, CRDs, admission
// webhooks, storage classes), the nodes (taints, labels). A reset of the lane does not undo those, and a scenario
// that runs on a damaged cluster measures the damage.
//
// The inventory fingerprints every such object (kind/namespace/name -> hash of its normalized content: no status, no
// server-set fields, no Secrets ever) and a baseline of it is kept next to the clean stamps. A check finds objects
// that were added, removed or changed since. Lane-owned namespaces (storefront-zoo*) are left to their own gate and
// stamp. Pods and events are not part of it (their owners are): a changed Deployment shows, a restarted pod does not.
//
// ZOO_INTEGRITY=on makes the reset's gate also require it; -integrity-baseline writes the baseline of a cluster that
// is known to be clean; -integrity-check prints what differs (exit 1).

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const integrityVersion = 1

// cluster-scoped kinds, and the namespaced kinds that are read cluster-wide (the lanes' namespaces filtered out).
var (
	integrityClusterKinds = []string{"namespaces", "nodes", "clusterroles", "clusterrolebindings", "customresourcedefinitions",
		"validatingwebhookconfigurations", "mutatingwebhookconfigurations", "storageclasses", "priorityclasses", "persistentvolumes"}
	integrityNamespacedKinds = []string{"deployments", "daemonsets", "statefulsets", "services", "configmaps", "networkpolicies",
		"resourcequotas", "limitranges", "roles", "rolebindings", "serviceaccounts", "ingresses", "cronjobs",
		"prometheusrules.monitoring.coreos.com", "servicemonitors.monitoring.coreos.com", "podmonitors.monitoring.coreos.com",
		"probes.monitoring.coreos.com"}
)

// integrityOn: on unless ZOO_INTEGRITY says otherwise (off, 0, false, no). Default on since 2026-12-12: an order-burst
// load a cancelled batch left behind kept three clusters unhealthy for hours; the check names it as an added object.
func integrityOn() bool {
	switch strings.ToLower(os.Getenv("ZOO_INTEGRITY")) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// clusterInventory: "kind/namespace/name" -> fingerprint.
type clusterInventory map[string]string

type integrityBaseline struct {
	Version int              `json:"version"`
	Cluster string           `json:"cluster"`
	At      time.Time        `json:"at"`
	Ref     string           `json:"ref,omitempty"` // the code the baseline was taken under (the queue applies the alert rules of the ref it runs)
	Items   clusterInventory `json:"items"`
}

// integrityMu: one baseline file per work dir, shared by the lanes of this runner.
var integrityMu sync.Mutex

func (r *runner) integrityPath() string { return filepath.Join(r.work, "cluster-integrity.json") }

// laneOwned: the namespaces whose content belongs to a lane (their gate and stamp cover them).
func laneOwned(ns string) bool { return strings.HasPrefix(ns, "storefront-zoo") }

// isCoreDNS: k3s' CoreDNS ConfigMap. Its NodeHosts key lists the nodes and their container addresses; k3s rewrites it
// (and its own "applied" record) every time a node container restarts, so it differs from the baseline after any
// restart of the machine's containers (after a collective container restart every cluster's baseline was stale and
// every batch was judged "unclean"). Nobody changes it by hand: what counts is the Corefile, still fingerprinted.
func isCoreDNS(ns, name string) bool { return ns == "kube-system" && name == "coredns" }

// fingerprint: the object's id and a hash of what defines it. ok=false: leave it out.
func fingerprint(kind string, o map[string]any) (id, fp string, ok bool) {
	md, _ := o["metadata"].(map[string]any)
	name, _ := md["name"].(string)
	ns, _ := md["namespace"].(string)
	if name == "" {
		return "", "", false
	}
	kind = strings.SplitN(kind, ".", 2)[0]
	if kind == "namespaces" {
		if laneOwned(name) { // the lane's own namespace: only that it exists
			return "namespaces//" + name, "exists", true
		}
	} else if ns != "" && laneOwned(ns) {
		return "", "", false
	}
	if kind == "secrets" || kind == "events" || kind == "pods" {
		return "", "", false
	}
	if kind == "persistentvolumes" { // a lane's volume is recreated by every reset (random name): the lane's gate covers it
		spec, _ := o["spec"].(map[string]any)
		if cr, _ := spec["claimRef"].(map[string]any); cr != nil {
			if cns, _ := cr["namespace"].(string); laneOwned(cns) {
				return "", "", false
			}
		}
	}
	ann, _ := md["annotations"].(map[string]any)
	if _, leader := ann["control-plane.alpha.kubernetes.io/leader"]; leader { // leader election records change all the time
		return "", "", false
	}
	norm := map[string]any{"labels": md["labels"]}
	if kind != "nodes" { // node annotations (k3s, the kubelet) change constantly
		clean := map[string]any{}
		for k, v := range ann {
			if strings.HasPrefix(k, "deployment.kubernetes.io/") {
				continue
			}
			clean[k] = v
		}
		if kind == "configmaps" && isCoreDNS(ns, name) { // k3s' own record of what it applied includes the node list too
			delete(clean, "objectset.rio.cattle.io/applied")
		}
		norm["annotations"] = clean
	}
	switch kind {
	case "nodes":
		spec, _ := o["spec"].(map[string]any)
		norm["taints"], norm["unschedulable"] = spec["taints"], spec["unschedulable"]
	case "configmaps", "serviceaccounts", "clusterroles", "clusterrolebindings", "roles", "rolebindings", "storageclasses", "priorityclasses":
		for k, v := range o { // content kinds have no spec: everything but the server's fields and apiVersion/kind
			if k != "metadata" && k != "status" && k != "apiVersion" && k != "kind" {
				norm[k] = v
			}
		}
		if kind == "configmaps" && isCoreDNS(ns, name) { // the Corefile stays in, the node list goes (see isCoreDNS)
			if d, ok := o["data"].(map[string]any); ok {
				nd := map[string]any{}
				for k, v := range d {
					if k != "NodeHosts" {
						nd[k] = v
					}
				}
				norm["data"] = nd
			}
		}
	default:
		norm["spec"] = o["spec"]
	}
	b, _ := json.Marshal(norm) // map keys are sorted: deterministic
	return kind + "/" + ns + "/" + name, sha(b)[:16], true
}

func parseInventory(kind string, out string, inv clusterInventory) error {
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return fmt.Errorf("%s: %w", kind, err)
	}
	for _, o := range list.Items {
		if id, fp, ok := fingerprint(kind, o); ok {
			inv[id] = fp
		}
	}
	return nil
}

// takeInventory reads the kinds above (one `kubectl get` each, a kind the cluster does not have is skipped).
func (r *runner) takeInventory(ctx context.Context) (clusterInventory, error) {
	inv := clusterInventory{}
	read := func(kind string, args ...string) error {
		out, err := r.kubectl(ctx, append([]string{"get", kind, "-o", "json"}, args...)...)
		if err != nil {
			if strings.Contains(err.Error(), "doesn't have a resource type") || strings.Contains(err.Error(), "no matches for kind") {
				return nil
			}
			return err
		}
		return parseInventory(kind, out, inv)
	}
	for _, k := range integrityClusterKinds {
		if err := read(k); err != nil {
			return nil, err
		}
	}
	for _, k := range integrityNamespacedKinds {
		if err := read(k, "-A"); err != nil {
			return nil, err
		}
	}
	return inv, nil
}

// diffInventory: what differs, at most max lines (the rest counted).
func diffInventory(base, now clusterInventory, max int) []string {
	var added, removed, changed []string
	for id, fp := range now {
		if b, ok := base[id]; !ok {
			added = append(added, "added "+id)
		} else if b != fp {
			changed = append(changed, "changed "+id)
		}
	}
	for id := range base {
		if _, ok := now[id]; !ok {
			removed = append(removed, "removed "+id)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(changed)
	all := append(append(removed, changed...), added...)
	if len(all) > max {
		all = append(all[:max], fmt.Sprintf("… and %d more", len(all)-max))
	}
	return all
}

func (r *runner) writeIntegrityBaseline(ctx context.Context) (int, error) {
	inv, err := r.takeInventory(ctx)
	if err != nil {
		return 0, err
	}
	b, _ := json.MarshalIndent(integrityBaseline{Version: integrityVersion, Cluster: wantContext, At: time.Now().UTC(), Ref: r.codeRef(ctx), Items: inv}, "", " ")
	tmp := r.integrityPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return 0, err
	}
	return len(inv), os.Rename(tmp, r.integrityPath())
}

// integrityProblems: what differs from the baseline ("" baseline: it is written now from the cluster as it is, loudly).
func (r *runner) integrityProblems(ctx context.Context) []string {
	integrityMu.Lock() // lanes reset at the same time: one writes a missing baseline, the other then compares with it
	defer integrityMu.Unlock()
	b, err := os.ReadFile(r.integrityPath())
	if err != nil {
		n, werr := r.writeIntegrityBaseline(ctx)
		if werr != nil {
			return []string{"cluster integrity: no baseline and the inventory failed: " + werr.Error()}
		}
		log.Printf("integrity: no baseline yet: %d objects of the cluster as it is now are the baseline (%s)", n, r.integrityPath())
		return nil
	}
	var base integrityBaseline
	if json.Unmarshal(b, &base) != nil || base.Version != integrityVersion || base.Cluster != wantContext {
		return []string{"cluster integrity: the baseline file is not usable (" + r.integrityPath() + ")"}
	}
	if ref := r.codeRef(ctx); baselineStale(base.Ref, ref) {
		// the queue applied the alert rules and monitoring objects of this ref before the batch: the cluster-level
		// objects legitimately differ from what the previous ref left. The gate was clean just now: this is the baseline.
		n, werr := r.writeIntegrityBaseline(ctx)
		log.Printf("integrity: the code ref changed (%s -> %s): baseline taken again (%d objects, error %v)", short(base.Ref), short(ref), n, werr)
		return nil
	}
	now, err := r.takeInventory(ctx)
	if err != nil {
		return []string{"cluster integrity: " + err.Error()}
	}
	var ps []string
	for _, d := range diffInventory(base.Items, now, 10) {
		ps = append(ps, "cluster integrity: "+d)
	}
	return ps
}

// codeRef: the commit of the checkout this runner runs from ("" when it cannot be told).
func (r *runner) codeRef(ctx context.Context) string {
	out, err := r.cmd(ctx, "", "git", "-C", r.repo, "rev-parse", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// baselineStale: the baseline was taken under another code ref (both known).
func baselineStale(was, now string) bool { return was != "" && now != "" && was != now }

func short(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
