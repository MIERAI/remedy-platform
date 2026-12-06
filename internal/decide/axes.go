// Package decide: the two axes of a cause and the platform's action for a conclusion.
//
// A conclusion says where the fault is (Where) and how it got there (Origin). What the platform then does —
// a fix template, a fix it builds from its own facts, a mitigation, a human's action, nothing — is decided
// here from the conclusion and the platform's facts, never written by a model.
//
// Step 1 (this version): the policies are the former tables of package ai (FixTemplates, MitigationTemplates,
// ManualCategories, PlatformFix), keyed by the 1.1 category, unchanged. The axes, the 1.1 category of each
// axis pair and the names of the new categories are defined here for accounting; no caller derives an action
// from the axes yet.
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
)

// Wheres: every Where, in the order above (contracts/diagnosis.schema.json lists the same values).
var Wheres = []Where{StartupConfig, RuntimeConfig, Resources, Probe, Scheduling, Image, Capacity, LoadImbalance,
	Credentials, Dependency, Network, DBInternal, Code, Spec, Observability, NotAFault}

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
