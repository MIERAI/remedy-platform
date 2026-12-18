package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the private queue configuration: machines, sets, the night window. Nothing in it belongs in the repository.
type Config struct {
	StateDir      string `yaml:"state_dir"`      // default: next to the config file
	JobsFile      string `yaml:"jobs_file"`      // default: jobs.yaml next to the config file
	ScenariosRoot string `yaml:"scenarios_root"` // local scenarios dir (main = its *.yaml, other built-in sets = its subdirs); default: the repo's
	Night         Night  `yaml:"night"`
	PollSeconds   int    `yaml:"poll_seconds"`
	QuietProbes   int    `yaml:"quiet_probes"` // consecutive free probes before a cluster is taken
	// QuietSeconds: and the cluster has been free for this long (since the first of those probes). Default
	// (quiet_probes-1)*poll_seconds, the old behavior; set it lower to take a free cluster sooner (the probes then
	// run every fast_poll_seconds while a task waits for it).
	QuietSeconds *int `yaml:"quiet_seconds"`
	// FastPollSeconds: the poll interval while something is going on (a batch started or ended, a free cluster
	// waits to become quiet for a task that could run on it). Default 5, never above poll_seconds.
	FastPollSeconds int `yaml:"fast_poll_seconds"`
	// HandoffProbes: free probes needed to continue on a cluster this controller itself released a moment ago (its
	// batch ended): nothing else was on it while the batch held the zoo lock. Default 1, never above quiet_probes.
	HandoffProbes int `yaml:"handoff_probes"`
	// RunningPollSeconds: how often the running batches alone are looked at between two full ticks (a light tick: no
	// probe of the other clusters, no dispatch). 0 = off. A batch that ended is then noticed within this many seconds
	// instead of within poll_seconds, and its cluster is released (and dispatched) at once.
	RunningPollSeconds int      `yaml:"running_poll_seconds"`
	DenyModels         []string `yaml:"deny_models"` // models no job may use
	// AutoReset: a cluster that no work of anybody is on and that stays unhealthy is reset (zoo.sh start: every lane
	// back to the baseline, the same reset a cancel triggers) instead of sitting idle until somebody notices
	// (2026-12-12: four of eleven clusters were idle for hours: a worker that never reconnected after a failed start, a
	// NetworkPolicy left by an aborted fault). Off by default.
	AutoReset AutoReset         `yaml:"auto_reset"`
	Sets      map[string]SetDef `yaml:"sets"`
	Machines  []Machine         `yaml:"machines"`
	RefSource string            `yaml:"ref_source"` // the controller's repository refs are shipped from to machines that lack them; default: the repo of the first machine without ssh
	// Metrics: host:port the controller serves GET /metrics on (Prometheus text format, metrics.go). Empty = off, the
	// default. No authentication: bind it to a loopback or private address.
	Metrics string `yaml:"metrics"`
	// Reset: what the queue's reset of a cluster runs (a cancel, auto_reset, zoo-queue reset). "start" (the default):
	// zoo.sh start, every lane back to its baseline in the cluster as it is. "rebuild": zoo.sh rebuild, the cluster is
	// deleted and built again with the lanes it had, then reset the same way. A reset can only undo what it knows of; a
	// rebuild also drops what a killed batch left behind (2026-12-13: a load generator of a cancelled scenario kept two
	// clusters unhealthy through every reset). With the image pull cache it took 67-297 s on 13 clusters rebuilt at once
	// on four machines, against a 254-343 s median for the reset.
	Reset string `yaml:"reset"`
	// ProbeDetails: the probe of an idle cluster also reports what a watcher outside the controller needs to tell its
	// troubles apart (2026-12-14): whether the cluster API answers on the machine (a dead port forward or docker publish
	// makes the cluster look unhealthy while the machine answers), the cleanup leases still pending in the work dir
	// (residue a reset will sweep) and the finished pods in the cluster (helpers that piled up). They are exported as
	// metrics only; no decision of the controller reads them. Costs two kubectl calls per idle probe. Off by default.
	ProbeDetails bool `yaml:"probe_details"`
	dir          string
}

// AutoReset: UnhealthyProbes consecutive unhealthy probes of an otherwise idle cluster start a reset; the same cluster
// is not reset again within MinIntervalMinutes (default 120), so a cluster that stays unhealthy after a reset is left
// for a human instead of being reset in a loop. UnhealthyProbes 0 = off.
type AutoReset struct {
	UnhealthyProbes    int `yaml:"unhealthy_probes"`
	MinIntervalMinutes int `yaml:"min_interval_minutes"`
}

func (a AutoReset) minInterval() time.Duration {
	if a.MinIntervalMinutes <= 0 {
		return 2 * time.Hour
	}
	return time.Duration(a.MinIntervalMinutes) * time.Minute
}

// Night is the cheap-window definition. Default 22:00-08:00 Asia/Tokyo.
type Night struct {
	Start string `yaml:"start"`
	End   string `yaml:"end"`
	TZ    string `yaml:"tz"`
}

// SetDef describes a scenario set. A set without Src is a built-in one: "main" or a subdirectory of the scenarios
// dir of the repository checkout on the machine. A set with Src is a private directory on the controller, shipped to the
// machine before each batch. Blind sets can only be run by an exam job, once (see ledger.go).
type SetDef struct {
	Src   string `yaml:"src"`
	Blind bool   `yaml:"blind"`
}

type Machine struct {
	Label      string         `yaml:"label"`
	SSH        string         `yaml:"ssh"`     // ssh target; empty = this machine
	Shell      string         `yaml:"shell"`   // command that reads a script on stdin (default "bash -s"); e.g. through a WSL wrapper
	Prelude    string         `yaml:"prelude"` // shell run first on the machine (PATH setup)
	Arch       string         `yaml:"arch"`
	Repo       string         `yaml:"repo"`        // remedy-platform checkout on the machine (the object store for the per-ref worktrees)
	SharedRefs bool           `yaml:"shared_refs"` // clusters of this machine may run different refs at the same time (their bin/ and Go caches are per cluster)
	WtDir      string         `yaml:"wt_dir"`      // where the per-ref worktrees live on the machine (default ~/zoo-queue-wt)
	Keys       map[string]Key `yaml:"keys"`        // arm key name -> private key file on THIS machine
	Guard      Guard          `yaml:"guard"`
	Clusters   []Cluster      `yaml:"clusters"`
}

type Key struct {
	File string `yaml:"file"`
	Var  string `yaml:"var"` // variable in the file that holds the key; default OPENAI_API_KEY
}

type Guard struct {
	MinFreeMemMB   int     `yaml:"min_free_mem_mb"`   // below this nothing new starts on the machine
	Lane2FreeMemMB int     `yaml:"lane2_free_mem_mb"` // below this a task uses 1 lane even if the cluster has more
	MaxLoad        float64 `yaml:"max_load"`          // 0 = no check
}

type Cluster struct {
	Name          string `yaml:"name"`
	WorkDir       string `yaml:"work_dir"`       // REMEDY_ZOO_DIR of this cluster
	Lanes         int    `yaml:"lanes"`          // lanes the cluster has (>=1)
	BusyCmd       string `yaml:"busy_cmd"`       // run on the machine; exit 0 = somebody else is using / about to use the cluster
	HealthCmd     string `yaml:"health_cmd"`     // run on the machine; non-zero exit = the cluster is unhealthy (e.g. node under pressure), not taken
	HealthWhy     string `yaml:"health_why"`     // run on the machine when health_cmd failed; its output (squeezed to one line) is the reason shown in the status
	BusyLocal     string `yaml:"busy_local"`     // same, run on the controller
	LedgerBase    string `yaml:"ledger_base"`    // dir in work_dir restored to ledger before every batch
	NoModelConfig string `yaml:"nomodel_config"` // zoo config without ai: (arm none)
	GitopsTag     string `yaml:"gitops_tag"`     // default baseline
}

// Job is one entry of the jobs file.
type Job struct {
	ID         string            `yaml:"id" json:"id"`
	Set        string            `yaml:"set" json:"set"`
	Ref        string            `yaml:"ref" json:"ref,omitempty"` // code the zoo runs: a commit sha or tag, never a moving name; empty = the machine's repo as it is
	IDs        []string          `yaml:"ids" json:"ids,omitempty"` // optional subset of the set
	Arm        Arm               `yaml:"arm" json:"arm"`
	Env        map[string]string `yaml:"env" json:"env,omitempty"` // e.g. ZOO_EVIDENCE: "off"
	Repeat     int               `yaml:"repeat" json:"repeat"`
	Shards     int               `yaml:"shards" json:"shards"` // split the set in N shards (zoo-split rule), each an independent task; `auto` = one per cluster the job may run on
	ShardsAuto bool              `yaml:"-" json:"shards_auto,omitempty"`
	Priority   int               `yaml:"priority" json:"priority"` // smaller runs first
	Window     string            `yaml:"window" json:"window"`     // any | night
	DependsOn  []string          `yaml:"depends_on" json:"depends_on,omitempty"`
	Unit       string            `yaml:"unit" json:"unit,omitempty"`         // comparison unit: all tasks of a unit run on one machine (default: the job id)
	MaxReruns  int               `yaml:"max_reruns" json:"max_reruns"`       // default 2; a written 0 means no rerun (kept as -1 internally, see Job.UnmarshalYAML)
	Machines   []string          `yaml:"machines" json:"machines,omitempty"` // optional allow-list
	Clusters   []string          `yaml:"clusters" json:"clusters,omitempty"` // optional allow-list of machine/cluster (pins a job to one cluster)
	Lanes      int               `yaml:"lanes" json:"lanes,omitempty"`
	Exam       bool              `yaml:"exam" json:"exam,omitempty"`
	Disabled   bool              `yaml:"disabled" json:"disabled,omitempty"`
	Note       string            `yaml:"note" json:"note,omitempty"`
	Exp        *JobExp           `yaml:"exp" json:"exp,omitempty"` // set when the job came out of an experiment (experiment.go)
	// Knowledge: a controller directory of learned knowledge entries (rules/*.yaml, optional overrides.yaml), shipped to
	// the machine before each batch; the runner gets it as ZOO_KNOWLEDGE_DIR (knowledge_runtime.shadow on).
	Knowledge string `yaml:"knowledge" json:"knowledge,omitempty"`
}

// Arm is the model configuration of a job; `none` (a bare scalar) runs the zoo config without an ai: section.
type Arm struct {
	None            bool   `yaml:"-" json:"none,omitempty"`
	Backend         string `yaml:"backend" json:"backend,omitempty"`
	URL             string `yaml:"url" json:"url,omitempty"`
	Model           string `yaml:"model" json:"model,omitempty"`
	ReasoningEffort string `yaml:"reasoning_effort" json:"reasoning_effort,omitempty"`
	MaxTokens       int    `yaml:"max_tokens" json:"max_tokens,omitempty"`
	Key             string `yaml:"key" json:"key,omitempty"` // key name, looked up in machine.keys
}

func (a *Arm) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		if strings.EqualFold(n.Value, "none") {
			*a = Arm{None: true}
			return nil
		}
		return fmt.Errorf("arm: %q (use `none` or a mapping)", n.Value)
	}
	type plain Arm
	var p plain
	if err := n.Decode(&p); err != nil {
		return err
	}
	*a = Arm(p)
	return nil
}

// MarshalYAML writes `none` back as the scalar it was read from (`add` rewrites the jobs file).
func (a Arm) MarshalYAML() (any, error) {
	if a.None {
		return "none", nil
	}
	type plain Arm
	return plain(a), nil
}

// Label names the arm in reports.
func (a Arm) Label() string {
	if a.None {
		return "none"
	}
	return a.Model
}

// UnmarshalYAML reads `shards: auto` and a written `max_reruns: 0` (2026-12-09: 0 was taken for "not written" and
// became the default 2, so a job could not say "no rerun").
func (j *Job) UnmarshalYAML(n *yaml.Node) error {
	auto, noRerun := false, false
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			switch {
			case k.Value == "shards" && v.Kind == yaml.ScalarNode && strings.EqualFold(v.Value, "auto"):
				auto = true
				n.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "0"}
			case k.Value == "max_reruns" && v.Kind == yaml.ScalarNode && v.Value == "0":
				noRerun = true
			}
		}
	}
	type plain Job
	var p plain
	if err := n.Decode(&p); err != nil {
		return err
	}
	*j = Job(p)
	j.ShardsAuto = auto
	if noRerun {
		j.MaxReruns = -1
	}
	return nil
}

// MarshalYAML writes `shards: auto` and `max_reruns: 0` back as they were read (`add` rewrites the jobs file).
func (j Job) MarshalYAML() (any, error) {
	type plain Job
	var n yaml.Node
	if err := n.Encode(plain(j)); err != nil {
		return nil, err
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		switch {
		case k.Value == "shards" && j.ShardsAuto:
			v.Tag, v.Value = "!!str", "auto"
		case k.Value == "max_reruns" && j.MaxReruns < 0:
			v.Value = "0"
		}
	}
	return &n, nil
}

// autoShards: one shard per cluster the job may run on (machines / clusters allow-lists), at least 1. Each cluster then
// gets one batch that keeps all its lanes busy (2026-12-09: with 13 lanes the shard count was guessed by hand per job).
func (c *Config) autoShards(j Job) int {
	n := 0
	for _, m := range c.Machines {
		if len(j.Machines) > 0 && !contains(j.Machines, m.Label) {
			continue
		}
		for _, cl := range m.Clusters {
			if len(j.Clusters) > 0 && !contains(j.Clusters, m.Label+"/"+cl.Name) {
				continue
			}
			n++
		}
	}
	return max(n, 1)
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

type JobsFile struct {
	Jobs        []Job        `yaml:"jobs"`
	Experiments []Experiment `yaml:"experiments"`
}

func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	abs, _ := filepath.Abs(path)
	c.dir = filepath.Dir(abs)
	if c.StateDir == "" {
		c.StateDir = filepath.Join(c.dir, "state")
	}
	if c.JobsFile == "" {
		c.JobsFile = filepath.Join(c.dir, "jobs.yaml")
	}
	if c.PollSeconds <= 0 {
		c.PollSeconds = 60
	}
	if c.QuietProbes <= 0 {
		c.QuietProbes = 3
	}
	if c.Night.Start == "" {
		c.Night.Start = "22:00"
	}
	if c.Night.End == "" {
		c.Night.End = "08:00"
	}
	if c.Night.TZ == "" {
		c.Night.TZ = "Asia/Tokyo"
	}
	for i := range c.Machines {
		m := &c.Machines[i]
		if m.Shell == "" {
			m.Shell = "bash -s"
		}
		for j := range m.Clusters {
			cl := &m.Clusters[j]
			if cl.Lanes < 1 {
				cl.Lanes = 1
			}
			if m.WtDir == "" {
				m.WtDir = "~/zoo-queue-wt"
			}
			if cl.GitopsTag == "" {
				cl.GitopsTag = "baseline"
			}
		}
	}
	return &c, c.Validate()
}

var labelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func (c *Config) Validate() error {
	if _, err := ParseWindow(c.Night.Start, c.Night.End, c.Night.TZ); err != nil {
		return fmt.Errorf("night: %w", err)
	}
	seen := map[string]bool{}
	for _, m := range c.Machines {
		if !labelRE.MatchString(m.Label) || seen[m.Label] {
			return fmt.Errorf("machine label %q empty, odd or duplicate", m.Label)
		}
		seen[m.Label] = true
		if m.Repo == "" || len(m.Clusters) == 0 {
			return fmt.Errorf("machine %s: repo and at least one cluster are required", m.Label)
		}
		cn := map[string]bool{}
		for _, cl := range m.Clusters {
			if !labelRE.MatchString(cl.Name) || cn[cl.Name] || cl.WorkDir == "" {
				return fmt.Errorf("machine %s: cluster %q needs a unique name and work_dir", m.Label, cl.Name)
			}
			cn[cl.Name] = true
		}
	}
	if len(c.Machines) == 0 {
		return fmt.Errorf("no machines")
	}
	switch c.Reset {
	case "":
		c.Reset = ResetStart
	case ResetStart, ResetRebuild:
	default:
		return fmt.Errorf("reset: %q is not %s or %s", c.Reset, ResetStart, ResetRebuild)
	}
	if c.Metrics != "" {
		if _, port, err := net.SplitHostPort(c.Metrics); err != nil || port == "" {
			return fmt.Errorf("metrics: %q is not host:port", c.Metrics)
		}
	}
	return nil
}

func (c *Config) Machine(label string) *Machine {
	for i := range c.Machines {
		if c.Machines[i].Label == label {
			return &c.Machines[i]
		}
	}
	return nil
}

func (c *Config) Denied(model string) bool {
	for _, d := range c.DenyModels {
		if d == model {
			return true
		}
	}
	return false
}

// SetSrc is where the controller reads a set's scenario files from.
func (c *Config) SetSrc(set string) string {
	if d, ok := c.Sets[set]; ok && d.Src != "" {
		return expandHome(d.Src)
	}
	root := expandHome(c.ScenariosRoot)
	if set == "main" {
		return root
	}
	return filepath.Join(root, set)
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

// LoadJobs reads the jobs file (yaml or json), applies defaults, rejects duplicate ids.
func LoadJobs(path string) ([]Job, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var f JobsFile
	if err := yaml.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	ids := map[string]bool{}
	for i := range f.Jobs {
		j := &f.Jobs[i]
		j.defaults()
		if j.ID == "" || ids[j.ID] {
			return nil, fmt.Errorf("%s: job id %q empty or duplicate", path, j.ID)
		}
		ids[j.ID] = true
	}
	expIDs := map[string]bool{}
	for i := range f.Experiments {
		e := &f.Experiments[i]
		if expIDs[e.ID] {
			return nil, fmt.Errorf("%s: experiment id %q duplicate", path, e.ID)
		}
		expIDs[e.ID] = true
		js, err := e.Expand()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		for _, j := range js {
			if ids[j.ID] {
				return nil, fmt.Errorf("%s: job id %q (experiment %s) duplicate", path, j.ID, e.ID)
			}
			ids[j.ID] = true
			f.Jobs = append(f.Jobs, j)
		}
	}
	return f.Jobs, nil
}

// LoadExperiments: the experiments of the jobs file, as written.
func LoadExperiments(path string) ([]Experiment, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var f JobsFile
	if err := yaml.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return f.Experiments, nil
}

func (j *Job) defaults() {
	if j.Repeat < 1 {
		j.Repeat = 1
	}
	if j.Shards < 1 {
		j.Shards = 1
	}
	if j.Window == "" {
		j.Window = "any"
	}
	if j.Unit == "" {
		j.Unit = j.ID
	}
	if j.MaxReruns == 0 { // not written; a written 0 arrives as -1
		j.MaxReruns = 2
	}
	if j.Lanes < 1 {
		j.Lanes = 1
	}
}

// CheckJob returns why a job can never run (a refusal), or nil.
func (c *Config) CheckJob(j Job, ledger *Ledger) error {
	if !labelRE.MatchString(j.ID) {
		return fmt.Errorf("odd job id")
	}
	if j.Set == "" {
		return fmt.Errorf("no set")
	}
	if _, ok := c.Sets[j.Set]; !ok && c.ScenariosRoot == "" {
		return fmt.Errorf("set %q is not defined and no scenarios_root", j.Set)
	}
	if err := checkRef(j.Ref); err != nil {
		return err
	}
	if j.Window != "any" && j.Window != "night" {
		return fmt.Errorf("window %q: any or night", j.Window)
	}
	if !j.Arm.None {
		if j.Arm.Backend == "" || j.Arm.Model == "" {
			return fmt.Errorf("arm needs backend and model (or `none`)")
		}
		if c.Denied(j.Arm.Model) {
			return fmt.Errorf("model %s is on the deny list", j.Arm.Model)
		}
	}
	if j.Knowledge != "" {
		if _, set := j.Env["ZOO_KNOWLEDGE_DIR"]; set {
			return fmt.Errorf("knowledge and env ZOO_KNOWLEDGE_DIR together")
		}
		if st, err := os.Stat(filepath.Join(expandHome(j.Knowledge), "rules")); err != nil || !st.IsDir() {
			return fmt.Errorf("knowledge %s: no rules/ directory", j.Knowledge)
		}
	}
	if d, ok := c.Sets[j.Set]; ok && d.Blind {
		if !j.Exam {
			return fmt.Errorf("set %s is blind: only a job marked exam: true may run it", j.Set)
		}
		if e := ledger.Find(j.Set); e != nil && e.Job != j.ID {
			return fmt.Errorf("blind set %s was already run by job %s on %s", j.Set, e.Job, e.At.Format("2006-01-02"))
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	k := make([]string, 0, len(m))
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}

var refRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{5,63}$`)

// checkRef: a job's code ref must be pinned (a sha or a tag): moving names would make two runs of one job differ.
func checkRef(r string) error {
	if r == "" {
		return nil
	}
	switch strings.ToLower(r) {
	case "head", "main", "master", "latest", "origin", "develop":
		return fmt.Errorf("ref %q is a moving name: pin a commit sha or a tag", r)
	}
	if !refRE.MatchString(r) || strings.Contains(r, "..") {
		return fmt.Errorf("ref %q: use a commit sha or a tag name", r)
	}
	return nil
}

func (c *Config) quietProbes() int { return max(c.QuietProbes, 1) }

// quietSeconds: how long a cluster must have been free before it is taken.
func (c *Config) quietSeconds() time.Duration {
	if c.QuietSeconds != nil {
		return time.Duration(max(*c.QuietSeconds, 0)) * time.Second
	}
	return time.Duration((c.quietProbes()-1)*max(c.PollSeconds, 1)) * time.Second
}

// fastPoll: the interval of the next tick while something is going on.
func (c *Config) fastPoll() time.Duration {
	poll := time.Duration(max(c.PollSeconds, 1)) * time.Second
	f := time.Duration(c.FastPollSeconds) * time.Second
	if f <= 0 {
		f = 5 * time.Second
	}
	return min(f, poll)
}

func (c *Config) handoffProbes() int {
	h := c.HandoffProbes
	if h <= 0 {
		h = 1
	}
	return min(h, c.quietProbes())
}

// runningPoll: the interval of the light ticks; 0 = none.
func (c *Config) runningPoll() time.Duration {
	if c.RunningPollSeconds <= 0 {
		return 0
	}
	return time.Duration(c.RunningPollSeconds) * time.Second
}
