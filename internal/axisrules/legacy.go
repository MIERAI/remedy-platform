package axisrules

import "github.com/MIERAI/remedy-platform/internal/decide"

// Legacy: the axes a 1.1 category implies. Every category of the vocabulary (ai.Categories) has an entry.
var Legacy = map[string]decide.Axes{
	"memory_leak":                       {Where: decide.Code, Origin: ""},
	"resource_limit_misconfiguration":   {Where: decide.Resources, Origin: ""},
	"cpu_saturation":                    {Where: decide.Resources, Origin: ""},
	"crash_loop_bad_config":             {Where: decide.StartupConfig, Origin: ""},
	"auth_credential_failure":           {Where: decide.Credentials, Origin: ""},
	"probe_misconfiguration":            {Where: decide.Probe, Origin: ""},
	"scheduling_failure":                {Where: decide.Scheduling, Origin: ""},
	"image_config_error":                {Where: decide.Image, Origin: ""},
	"dependency_failure":                {Where: decide.Dependency, Origin: ""},
	"db_latency":                        {Where: decide.DBInternal, Origin: ""},
	"db_connection_exhaustion":          {Where: decide.RuntimeConfig, Origin: ""},
	"network_issue":                     {Where: decide.Network, Origin: ""},
	"disk_pressure":                     {Where: decide.Resources, Origin: ""},
	"traffic_spike":                     {Where: decide.Capacity, Origin: decide.External},
	"config_drift":                      {Where: "", Origin: decide.OutOfBand},
	"bad_deployment":                    {Where: decide.Code, Origin: decide.GitopsChange},
	"graceful_termination_not_incident": {Where: decide.NotAFault, Origin: ""},
	"unknown":                           {Where: "", Origin: ""},
	"no_traffic":                        {Where: decide.NotAFault, Origin: ""},
	"observability_gap":                 {Where: decide.Observability, Origin: ""},
	"hotspot":                           {Where: decide.Spec, Origin: ""},
	"hotspot-unneeded":                  {Where: decide.Spec, Origin: ""},
	"load-assumption":                   {Where: decide.Spec, Origin: ""},
	"domain-gap":                        {Where: decide.Spec, Origin: ""},
	"rule-gap":                          {Where: decide.Spec, Origin: ""},
	"external":                          {Where: decide.Dependency, Origin: decide.External},
	"recovered":                         {Where: decide.NotAFault, Origin: ""},
}

// NewCategory: a category of the two-axis vocabulary that has no 1.1 name of its own.
type NewCategory struct {
	Axes   decide.Axes
	Legacy string // the 1.1 category it is scored as under the old labels
	Desc   string
}

// NewCategories: the new names and their 1.1 counterparts (old-label scores stay computable).
var NewCategories = map[string]NewCategory{
	"runtime_config_value": {decide.Axes{Where: decide.RuntimeConfig, Origin: ""}, "crash_loop_bad_config",
		"the process runs, but a configuration value (timeout, interval, deadline, retry, target) makes it misbehave"},
	"config_regression": {decide.Axes{Where: "", Origin: decide.GitopsChange}, "bad_deployment",
		"a configuration change deployed through the repository introduced the fault; reverting that change fixes it"},
	"load_imbalance": {decide.Axes{Where: decide.LoadImbalance, Origin: ""}, "hotspot",
		"total demand is normal but concentrated on a few replicas / partitions / keys"},
	"db_internal": {decide.Axes{Where: decide.DBInternal, Origin: ""}, "db_latency",
		"the fault is inside the database (locks, long transactions, sequences, constraints, triggers)"},
	"stray_object": {decide.Axes{Where: decide.StrayObject, Origin: decide.OutOfBand}, "config_drift",
		"an object the repository does not declare (hand-made copy, leftover workload or schedule) causes the fault"},
}

// legacyByWhere: the 1.1 category a new name that implies no where (config_regression) is scored as, by the
// conclusion's where. A where without an entry keeps the name's own 1.1 counterpart (bad_deployment).
var legacyByWhere = map[decide.Where]string{
	decide.StartupConfig: "crash_loop_bad_config",
	decide.RuntimeConfig: "crash_loop_bad_config", // the 1.1 vocabulary has nothing closer
	decide.Resources:     "resource_limit_misconfiguration",
	decide.Probe:         "probe_misconfiguration",
	decide.Scheduling:    "scheduling_failure",
	decide.Image:         "image_config_error",
}

// CategoryForWhere: the 1.1 category a where value stands for (the same table config_regression is scored by);
// false for a where without one (e.g. dependency, code: several categories fit, or none).
func CategoryForWhere(where string) (string, bool) {
	c, ok := legacyByWhere[decide.Where(where)]
	return c, ok
}

// LegacyName: the 1.1 category of a category name (itself when it is not a new name).
func LegacyName(category string) string {
	return LegacyNameFor(category, "")
}

// LegacyNameFor: the 1.1 category of a category name with the conclusion's where (itself when it is not a new
// name). A new name that implies no where of its own takes the 1.1 category of the where, when there is one.
func LegacyNameFor(category, where string) string {
	n, ok := NewCategories[category]
	if !ok {
		return category
	}
	if n.Axes.Where == "" {
		if l := legacyByWhere[decide.Where(where)]; l != "" {
			return l
		}
	}
	return n.Legacy
}

// AxesOf: the axes a category name implies (new or 1.1); false when the name is neither.
func AxesOf(category string) (decide.Axes, bool) {
	if n, ok := NewCategories[category]; ok {
		return n.Axes, true
	}
	a, ok := Legacy[category]
	return a, ok
}

// verifyByWhere: the 1.1 category whose verify default (user config verify.defaults) checks a fix of that place.
// Network (2026-12-17): the only fix of a network fault is the revert of a commit that changed the workload's own pod
// template network fields (action_policy.revert_network_fields); the network_issue default checks it.
var verifyByWhere = map[decide.Where]string{
	decide.StartupConfig: "crash_loop_bad_config",
	decide.RuntimeConfig: "crash_loop_bad_config",
	decide.Resources:     "resource_limit_misconfiguration",
	decide.Probe:         "probe_misconfiguration",
	decide.Scheduling:    "scheduling_failure",
	decide.Capacity:      "traffic_spike",
	decide.Image:         "image_config_error",
	decide.Observability: "observability_gap",
	decide.Network:       "network_issue",
}

// VerifyCategories: the categories whose verify default applies to a proposal, in order: the category itself, its
// 1.1 counterpart (a new name), the 1.1 category of its where. A configured default for the category always wins.
func VerifyCategories(category, where string) []string {
	out := []string{category}
	if l := LegacyNameFor(category, where); l != category {
		out = append(out, l)
	}
	if c := verifyByWhere[decide.Where(where)]; c != "" && c != out[len(out)-1] && c != category {
		out = append(out, c)
	}
	return out
}
