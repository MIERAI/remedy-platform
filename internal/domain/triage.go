// Package domain: the triage of domain diagnosis (design: domain diagnosis, spec v1). Before the model starts, the
// platform sorts an incident into one or two domains from what it has already observed — event reasons, pod states,
// node conditions, component states, error texts, anomaly alerts — and only the experts of those domains are applied
// to the diagnosis (ai.DomainExperts). Unknown = no domain = the generic path.
//
// Deterministic: the same observation gives the same domains; no model call. Adapters (the Cloud-OpsBench replay in
// cmd/remedy, the live symptom in FromSymptom) turn what they read into Signals; Triage maps signals to domains. Every
// signal is generic Kubernetes / service knowledge: nothing here names an environment, a service or an incident.
package domain

import (
	"fmt"
	"sort"
	"strings"
)

// Domains.
const (
	Node       = "node"       // node and control-plane components (kubelet, container runtime, kube-proxy, scheduler, ...)
	Image      = "image"      // image pull (reference, registry, pull credentials)
	Scheduling = "scheduling" // placement refused by the scheduler (selectors, affinity, taints, cordon, capacity, volumes)
	Admission  = "admission"  // object creation refused (quotas, admission, missing references such as a service account)
	App        = "app"        // application code and runtime (crashes, probes, OOM, resource use, request errors)
	Database   = "database"   // database internals (locks, long transactions, connections)
	Network    = "network"    // network and performance (Services, endpoints, connectivity, latency)
)

// Domains: every domain, in triage priority order.
var Domains = []string{Node, Image, Scheduling, Admission, App, Database, Network}

// Signal kinds: what an adapter saw before diagnosis.
const (
	SigComponentDown = "component_down"     // a node / control-plane component is not running
	SigNodeNotReady  = "node_not_ready"     // a node is NotReady / Unknown, or pods were evicted / marked for it
	SigSandbox       = "sandbox_failure"    // pod sandbox / container runtime errors (not an OOM of the container)
	SigUnassigned    = "pending_unassigned" // Pending pods with no node and no scheduling event at all
	SigImagePull     = "image_pull"         // ErrImagePull / ImagePullBackOff / a failed pull
	SigUnschedulable = "unschedulable"      // FailedScheduling / PodScheduled=False with a scheduler reason
	SigCreateRefused = "create_refused"     // a controller could not create pods: forbidden, quota, missing reference
	SigQuotaFull     = "quota_full"         // a ResourceQuota is used up
	SigCrash         = "crash"              // crash loop, restarts, OOM kill, failing probes, mount / permission errors
	SigDBLock        = "db_lock"            // lock waits, blocked sessions, long transactions
	SigDBErrors      = "db_errors"          // database errors (connections exhausted, deadlocks, ...)
	SigNoEndpoints   = "no_endpoints"       // a Service routes to no ready pod / to the wrong pods
	SigResource      = "resource_anomaly"   // CPU / memory / disk / file-I/O anomaly of a running workload
	SigLatency       = "latency"            // latency, throughput or traffic anomaly
	SigConnErrors    = "connection_errors"  // connection refused / reset / timeout / name resolution in error texts
	SigRequestErrors = "request_errors"     // request errors (5xx, error logs) of running workloads
)

// rules: signal → domains it points to, in priority order (the first signals decide the first domains).
// downstream: a signal that every fault of a serving workload causes further along (a Service with no ready pod, its
// callers' connection and request errors); it names a domain only when no local fault signal named one.
var rules = []struct {
	sig        string
	domains    []string
	downstream bool
}{
	{SigComponentDown, []string{Node}, false},
	{SigNodeNotReady, []string{Node}, false},
	{SigSandbox, []string{Node}, false},
	{SigUnassigned, []string{Node}, false},
	{SigImagePull, []string{Image}, false},
	{SigCreateRefused, []string{Admission}, false},
	{SigQuotaFull, []string{Admission}, false},
	{SigUnschedulable, []string{Scheduling}, false},
	{SigCrash, []string{App}, false},
	{SigDBLock, []string{Database}, false},
	{SigDBErrors, []string{Database}, false},
	{SigNoEndpoints, []string{Network}, true},
	{SigResource, []string{App, Network}, false},
	{SigLatency, []string{Network, App}, false},
	{SigConnErrors, []string{Network}, true},
	{SigRequestErrors, []string{App}, true},
}

// Signals: kind → short evidence excerpts (at most a few per kind).
type Signals map[string][]string

const maxEvidence = 3

// Add records one excerpt of a signal (kept short; duplicates and excerpts past maxEvidence are dropped, the signal
// itself still counts).
func (s Signals) Add(kind, evidence string) {
	evidence = clip(oneLine(evidence), 200)
	for _, e := range s[kind] {
		if e == evidence {
			return
		}
	}
	if len(s[kind]) >= maxEvidence {
		return
	}
	s[kind] = append(s[kind], evidence)
}

// Has: the signal was seen.
func (s Signals) Has(kind string) bool { _, ok := s[kind]; return ok }

// MaxDomains: the most domains triage names (spec v1 §2 / revision B: at most two candidates).
const MaxDomains = 2

// Result: the triage of one incident.
type Result struct {
	// Domains: strongest first, at most MaxDomains; empty = unknown (no expert, the generic path).
	Domains []string `json:"domains"`
	// Reasons: "<domain> ← <signal>: <evidence>", one per domain named, then the signals that named no new domain.
	Reasons []string `json:"reasons,omitempty"`
	// Signals: the kinds seen, sorted (for the record).
	Signals []string `json:"signals,omitempty"`
}

// Unknown: no domain.
func (r Result) Unknown() bool { return len(r.Domains) == 0 }

// Has: d is one of the domains.
func (r Result) Has(d string) bool {
	for _, x := range r.Domains {
		if x == d {
			return true
		}
	}
	return false
}

// Triage maps signals to at most MaxDomains domains, in rule priority order. Deterministic.
func Triage(s Signals) Result {
	var r Result
	for k := range s {
		r.Signals = append(r.Signals, k)
	}
	sort.Strings(r.Signals)
	local := false
	for _, rule := range rules {
		if !rule.downstream && s.Has(rule.sig) {
			local = true
		}
	}
	for _, rule := range rules {
		if !s.Has(rule.sig) {
			continue
		}
		ev := ""
		if l := s[rule.sig]; len(l) > 0 {
			ev = ": " + l[0]
		}
		named := false
		for _, d := range rule.domains {
			if rule.downstream && local {
				break // a consequence of the local fault already named
			}
			if len(r.Domains) >= MaxDomains || r.Has(d) {
				continue
			}
			r.Domains = append(r.Domains, d)
			r.Reasons = append(r.Reasons, fmt.Sprintf("%s ← %s%s", d, rule.sig, ev))
			named = true
		}
		if !named {
			r.Reasons = append(r.Reasons, fmt.Sprintf("(also) %s%s", rule.sig, ev))
		}
	}
	return r
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
