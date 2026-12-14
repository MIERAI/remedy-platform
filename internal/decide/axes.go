// Package decide: the two axes of a cause and the platform's action for a conclusion.
//
// A conclusion says where the fault is (Where) and how it got there (Origin). What the platform then does —
// a fix template, a fix it builds from its own facts, a mitigation, a human's action, nothing — is decided
// here from the conclusion and the platform's facts, never written by a model.
//
// Policies keyed by category (the former tables of package ai) still give fix templates, platform mitigations,
// manual categories and the drift resync. Decide then applies the axis rules on top: a cause a human must act on
// is reported, a configuration change that came through the repository is reverted from its history, and the
// model-filled template fix can be demoted to a suggestion (TemplateMode).
package decide

// Where: where the fault is — the place a fix has to change.
type Where string

// Values of Where.
const (
	StartupConfig Where = "startup_config" // the process / container does not start because of its configuration
	RuntimeConfig Where = "runtime_config" // the process runs, a configuration value makes it misbehave
	Resources     Where = "resources"      // cpu / memory / ephemeral-storage limits and requests, runtime memory sizing
	Probe         Where = "probe"          // liveness / readiness / startup probes
	Scheduling    Where = "scheduling"     // pods cannot be placed (selectors, affinity, taints, topology, quota)
	Image         Where = "image"          // the image cannot be pulled or is refused by the runtime
	Capacity      Where = "capacity"       // total demand above the current capacity
	LoadImbalance Where = "load_imbalance" // total demand fine, unevenly spread over replicas / partitions / keys
	Credentials   Where = "credentials"    // credentials rejected (wrong, expired, rotated)
	Dependency    Where = "dependency"     // a downstream service / middleware / external API fails
	Network       Where = "network"        // DNS, network policy, service routing, mTLS, partition
	DBInternal    Where = "db_internal"    // inside the database: locks, sequences, constraints, triggers, long transactions
	Code          Where = "code"           // an application defect a configuration change does not cure
	Spec          Where = "spec"           // a gap in the factory's design book (rule, value, load assumption, hotspot)
	Observability Where = "observability"  // the monitoring is wrong (metric missing / renamed), the system is not
	NotAFault     Where = "not_a_fault"    // normal termination, no traffic, already recovered
	StrayObject   Where = "stray_object"   // an object the repository does not declare; deleting it cures the fault
	// Admission (vocabulary v0.2 and later, VocabV02): an admission webhook / policy / pod-security standard rejects the
	// creation or update of an object. Not in Wheres: with the vocabulary off it is not a where at all.
	Admission Where = "admission"
	// NodeComponent (vocabulary v0.3 only, VocabV03): a Kubernetes system component workloads depend on (kubelet,
	// container runtime, kube-proxy, CNI agent; scheduler, controller manager) is down or misbehaving. Not in Wheres.
	NodeComponent Where = "node_component"
)

// Wheres: every Where, in the order above (contracts/diagnosis.schema.json lists the same values).
var Wheres = []Where{StartupConfig, RuntimeConfig, Resources, Probe, Scheduling, Image, Capacity, LoadImbalance,
	Credentials, Dependency, Network, DBInternal, Code, Spec, Observability, NotAFault, StrayObject}

// WhereDesc: one line per Where, shown to the model (LABELING.md in the evaluation data has the same definitions).
var WhereDesc = map[Where]string{
	StartupConfig: "the process / container does not start because of its configuration (bad flag, missing env / key / file / volume, security context)",
	RuntimeConfig: "the process runs, but a configuration value (timeout, interval, deadline, retry, pool size, target address) makes it misbehave",
	Resources:     "cpu / memory / ephemeral-storage limits or requests, runtime memory sizing (usage flat, not growing); also requests too large to schedule",
	Probe:         "a liveness / readiness / startup probe kills healthy containers or keeps them out of traffic",
	Scheduling:    "pods cannot be placed because of placement constraints (selector, affinity, taints, topology, quota)",
	Image:         "the image cannot be pulled, or the manifest names a wrong image reference",
	Capacity:      "total demand exceeds the current capacity (replicas, autoscaling maximum)",
	LoadImbalance: "total demand is normal, but traffic / work is concentrated on a few replicas, partitions or keys",
	Credentials:   "credentials (password, token, certificate) are wrong, expired or rotated",
	Dependency:    "a downstream service, middleware or external API itself fails; this workload's configuration is right",
	Network:       "connectivity: DNS, network policy, service selector / port routing, mTLS, partition",
	DBInternal:    "inside the database: locks, long transactions, sequences, constraints, triggers, database parameters",
	Code:          "an application defect (leak, logic error, regression in a new version) a configuration change does not cure",
	Spec:          "a gap in the factory API's design book (rule, value mapping, load assumption, hotspot marking)",
	Observability: "the monitoring is wrong (metric missing / renamed, scrape config); the system itself is fine",
	NotAFault:     "not a fault: normal termination, no traffic, already recovered, only a stale object keeps an alert firing",
	StrayObject:   "an object the repository does not declare (hand-made copy, leftover workload / schedule) causes it; deleting it cures it",
	Admission:     "an admission webhook / admission policy / pod-security standard rejects the creation or update of the object; the object never reaches scheduling",
	NodeComponent: "a Kubernetes system component workloads depend on is down or misbehaving: on a node the kubelet, container runtime, kube-proxy or CNI agent; on the control plane the scheduler, controller manager or another; seen as pods Pending with no scheduling events, pods not started, services not reachable, or a node NotReady",
}

// Origin: how the faulty state got into the system.
type Origin string

// Values of Origin.
const (
	GitopsChange Origin = "gitops_change" // through the gitops repository and the normal deployment
	OutOfBand    Origin = "out_of_band"   // a change made around the repository (kubectl edit / patch / scale, hand-made object)
	External     Origin = "external"      // from outside the cluster (user traffic, provider, external service)
	NoChange     Origin = "no_change"     // no recent change: a latent configuration or defect met new conditions
	UnknownO     Origin = "unknown"       // the facts do not tell
)

// Origins: every Origin, in the order above.
var Origins = []Origin{GitopsChange, OutOfBand, External, NoChange, UnknownO}

// OriginDesc: one line per Origin, shown to the model.
var OriginDesc = map[Origin]string{
	GitopsChange: "the faulty state came in through the gitops repository and the normal rollout (needs a recent rollout in the context)",
	OutOfBand:    "the faulty state was made around the repository (kubectl edit / patch / scale / set, a hand-made object, a change run inside the database)",
	External:     "from outside the cluster: user traffic, a provider, an external service, an injected external condition",
	NoChange:     "no recent change: a latent configuration or defect met new conditions",
	UnknownO:     "the evidence does not tell how it got there",
}
