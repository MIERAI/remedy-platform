package decide

// Axes: a pair of axis values; an empty value = not implied by the category (left to the evidence / facts).
type Axes struct {
	Where  Where
	Origin Origin
}

// Legacy: the axes a 1.1 category implies. Every category of the vocabulary (ai.Categories) has an entry.
var Legacy = map[string]Axes{
	"memory_leak":                       {Code, ""},
	"resource_limit_misconfiguration":   {Resources, ""},
	"cpu_saturation":                    {Resources, ""},
	"crash_loop_bad_config":             {StartupConfig, ""},
	"auth_credential_failure":           {Credentials, ""},
	"probe_misconfiguration":            {Probe, ""},
	"scheduling_failure":                {Scheduling, ""},
	"image_config_error":                {Image, ""},
	"dependency_failure":                {Dependency, ""},
	"db_latency":                        {DBInternal, ""},
	"db_connection_exhaustion":          {RuntimeConfig, ""},
	"network_issue":                     {Network, ""},
	"disk_pressure":                     {Resources, ""},
	"traffic_spike":                     {Capacity, External},
	"config_drift":                      {"", OutOfBand},
	"bad_deployment":                    {Code, GitopsChange},
	"graceful_termination_not_incident": {NotAFault, ""},
	"unknown":                           {"", ""},
	"no_traffic":                        {NotAFault, ""},
	"observability_gap":                 {Observability, ""},
	"hotspot":                           {Spec, ""},
	"hotspot-unneeded":                  {Spec, ""},
	"load-assumption":                   {Spec, ""},
	"domain-gap":                        {Spec, ""},
	"rule-gap":                          {Spec, ""},
	"external":                          {Dependency, External},
	"recovered":                         {NotAFault, ""},
}

// NewCategory: a category of the two-axis vocabulary that has no 1.1 name of its own.
type NewCategory struct {
	Axes   Axes
	Legacy string // the 1.1 category it is scored as under the old labels
	Desc   string
}

// NewCategories: the new names and their 1.1 counterparts (old-label scores stay computable).
var NewCategories = map[string]NewCategory{
	"runtime_config_value": {Axes{RuntimeConfig, ""}, "crash_loop_bad_config",
		"the process runs, but a configuration value (timeout, interval, deadline, retry, target) makes it misbehave"},
	"config_regression": {Axes{"", GitopsChange}, "bad_deployment",
		"a configuration change deployed through the repository introduced the fault; reverting that change fixes it"},
	"load_imbalance": {Axes{LoadImbalance, ""}, "hotspot",
		"total demand is normal but concentrated on a few replicas / partitions / keys"},
	"db_internal": {Axes{DBInternal, ""}, "db_latency",
		"the fault is inside the database (locks, long transactions, sequences, constraints, triggers)"},
	"stray_object": {Axes{StrayObject, OutOfBand}, "config_drift",
		"an object the repository does not declare (hand-made copy, leftover workload or schedule) causes the fault"},
}

// legacyByWhere: the 1.1 category a new name that implies no where (config_regression) is scored as, by the
// conclusion's where. A where without an entry keeps the name's own 1.1 counterpart (bad_deployment).
var legacyByWhere = map[Where]string{
	StartupConfig: "crash_loop_bad_config",
	RuntimeConfig: "crash_loop_bad_config", // the 1.1 vocabulary has nothing closer
	Resources:     "resource_limit_misconfiguration",
	Probe:         "probe_misconfiguration",
	Scheduling:    "scheduling_failure",
	Image:         "image_config_error",
}

// CategoryForWhere: the 1.1 category a where value stands for (the same table config_regression is scored by);
// false for a where without one (e.g. dependency, code: several categories fit, or none).
func CategoryForWhere(where string) (string, bool) {
	c, ok := legacyByWhere[Where(where)]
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
		if l := legacyByWhere[Where(where)]; l != "" {
			return l
		}
	}
	return n.Legacy
}

// AxesOf: the axes a category name implies (new or 1.1); false when the name is neither.
func AxesOf(category string) (Axes, bool) {
	if n, ok := NewCategories[category]; ok {
		return n.Axes, true
	}
	a, ok := Legacy[category]
	return a, ok
}

// ValidWhere / ValidOrigin: the value is one of the axis values.
func ValidWhere(w string) bool {
	for _, x := range Wheres {
		if string(x) == w {
			return true
		}
	}
	return false
}

func ValidOrigin(o string) bool {
	for _, x := range Origins {
		if string(x) == o {
			return true
		}
	}
	return false
}

// verifyByWhere: the 1.1 category whose verify default (user config verify.defaults) checks a fix of that place.
var verifyByWhere = map[Where]string{
	StartupConfig: "crash_loop_bad_config",
	RuntimeConfig: "crash_loop_bad_config",
	Resources:     "resource_limit_misconfiguration",
	Probe:         "probe_misconfiguration",
	Scheduling:    "scheduling_failure",
	Capacity:      "traffic_spike",
	Image:         "image_config_error",
	Observability: "observability_gap",
}

// VerifyCategories: the categories whose verify default applies to a proposal, in order: the category itself, its
// 1.1 counterpart (a new name), the 1.1 category of its where. A configured default for the category always wins.
func VerifyCategories(category, where string) []string {
	out := []string{category}
	if l := LegacyNameFor(category, where); l != category {
		out = append(out, l)
	}
	if c := verifyByWhere[Where(where)]; c != "" && c != out[len(out)-1] && c != category {
		out = append(out, c)
	}
	return out
}
