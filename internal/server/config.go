package server

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/cascade"
	"github.com/MIERAI/remedy-platform/internal/context/activity"
	"github.com/MIERAI/remedy-platform/internal/context/alertrule"
	"github.com/MIERAI/remedy-platform/internal/context/dbstate"
	"github.com/MIERAI/remedy-platform/internal/context/externalactors"
	"github.com/MIERAI/remedy-platform/internal/context/factorymanifest"
	"github.com/MIERAI/remedy-platform/internal/context/kubestate"
	"github.com/MIERAI/remedy-platform/internal/context/recentchange"
	"github.com/MIERAI/remedy-platform/internal/context/siblings"
	"github.com/MIERAI/remedy-platform/internal/context/signals"
	"github.com/MIERAI/remedy-platform/internal/context/upstream"
	"github.com/MIERAI/remedy-platform/internal/context/workloadspec"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/deadletter"
	"github.com/MIERAI/remedy-platform/internal/deploc"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/fixer/gitops"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
	"github.com/MIERAI/remedy-platform/internal/regress"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/scan"
	"github.com/MIERAI/remedy-platform/internal/source/kubelogs"
	"github.com/MIERAI/remedy-platform/internal/source/kubeobj"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
	"github.com/MIERAI/remedy-platform/internal/source/traces"
	"github.com/MIERAI/remedy-platform/internal/supervise"
	"github.com/MIERAI/remedy-platform/internal/verify"
	"github.com/MIERAI/remedy-platform/internal/verifycheck"
)

// Config: remedy.yaml. Sections other workstreams need (repos, fixers, store, ledger) are kept for their
// wiring functions; unknown top-level keys are kept in Extra.
type Config struct {
	Sources map[string]SourceConfig `yaml:"sources"`
	Rules   []string                `yaml:"rules"` // rule directories
	Intake  IntakeConfig            `yaml:"intake"`
	// DeadLetter: what intake drops is made visible (intakedl.go; A5 step 2; nil = off).
	DeadLetter *DeadLetterConfig        `yaml:"dead_letter,omitempty"`
	Manifests  []factorymanifest.Config `yaml:"manifests"`
	// RecentChange: the recent-change context (design §6.7): did the target roll out shortly before
	// the symptom? nil = not looked up (rollback rules then never match).
	RecentChange *RecentChangeConfig `yaml:"recent_change,omitempty"`
	// Signals: request rate vs its baseline and kubelet probe results of the target (design §6.13, context/
	// signals). nil = not looked up (the traffic-spike / liveness-path rules then never match).
	Signals *SignalsConfig `yaml:"signals,omitempty"`
	// DBState: database internals (locks, long transactions, sequences, constraints / triggers) from postgres-exporter
	// metrics. nil = not looked up.
	DBState *DBStateConfig `yaml:"db_state,omitempty"`
	// Activity: the target's own work (request / failure rate, error and throughput counters, backlog gauges) against
	// its usual level (context/activity). nil = not looked up.
	Activity *ActivityConfig `yaml:"activity,omitempty"`
	// Siblings: error / throughput counters of the OTHER workloads of the symptom's namespace (design §6.15,
	// context/siblings). nil = not looked up.
	Siblings *SiblingsConfig `yaml:"siblings,omitempty"`
	// Diagnosis: how many diagnoses run at the same time (cascade.go; default 1).
	Diagnosis DiagnosisConfig `yaml:"diagnosis,omitempty"`
	// Cascade: root-first holding of pure service-level incidents (cascade.go, design §6.18; on by default).
	Cascade CascadeConfig `yaml:"cascade,omitempty"`
	// Logs: container logs as evidence (design §6.17, source/kubelogs): the target's recent lines as a document and,
	// for the AI, the read-only source "logs". nil = no logs.
	Logs *LogsConfig `yaml:"logs,omitempty"`
	// Traces: distributed traces as evidence (design §6.21, source/traces): Jaeger or Tempo, read-only. nil = off.
	Traces *TracesConfig `yaml:"traces,omitempty"`
	// KubeObjects: Kubernetes objects the AI may read itself (source "kube": a fixed allowlist of kinds, no Secrets or
	// ConfigMaps, one namespace per query, redacted; source/kubeobj). Needs a read-only kubeconfig. nil = off.
	KubeObjects *KubeObjectsConfig `yaml:"kube_objects,omitempty"`
	// DbObserve: a read-only view of what the database is doing now (source "pg": three fixed queries, no SQL from the
	// model; source/pgobserve). Command is the connection prefix, e.g. [kubectl, exec, ..., --, psql, -U, monitor, -d, db]. nil = off.
	DbObserve *DbObserveConfig `yaml:"db_observe,omitempty"`
	// ExternalActors: objects of the named kinds (custom resources: an experiment, a rollout controller, an operator's
	// resource) in the symptom's namespace as the document external_actors, whenever one exists (context/externalactors). nil = off.
	ExternalActors *ExternalActorsConfig `yaml:"external_actors,omitempty"`
	// KubeState: read-only Kubernetes API facts about the target and its namespace (Pending pods and why, pods that
	// cannot be created, init containers, Services that route nowhere, HPA at max, NetworkPolicy / DNS hints; design
	// §6.14, context/kubestate). nil = not looked up (the rules on these facts never match).
	KubeState *KubeStateConfig `yaml:"kube_state,omitempty"`
	// Differential: the model-free differential diagnosis (internal/diffdx, differential.go); nil = off.
	Differential *DifferentialConfig `yaml:"differential,omitempty"`
	// DepLocalization: dependency-based localization (internal/deploc, deploc.go); nil = off.
	DepLocalization *deploc.Config `yaml:"dep_localization,omitempty"`
	// KnowledgeRuntime: the knowledge entries' runtime status (knowledge.go, design §7.6); nil = off.
	KnowledgeRuntime *KnowledgeRuntimeConfig `yaml:"knowledge_runtime,omitempty"`
	// KnowledgePolicyCfg: the thresholds of the knowledge loop (knowledgepolicy.go); nil = knowledge.DefaultPolicy.
	KnowledgePolicyCfg *KnowledgePolicyConfig `yaml:"knowledge_policy,omitempty"`
	// WorkloadSpec: give the diagnoser the target workload as its gitops repo renders it (probes, env, image,
	// resources, replicas; context/workloadspec). Needs Target.Repo (workload_repos) and kustomize / kubectl /
	// helm on PATH for the rendering (else the base manifest).
	WorkloadSpec bool                  `yaml:"workload_spec,omitempty"`
	Repos        map[string]RepoConfig `yaml:"repos"`
	Limits       Limits                `yaml:"limits"`
	// LiveAfter: "10m" (LiveAt = merge + 10m) or "manual" (only `remedy live` sets it). Default 0: live at merge.
	LiveAfter string       `yaml:"live_after"`
	Verify    VerifyConfig `yaml:"verify"`
	Interval  Duration     `yaml:"interval"`   // between passes (serve); default 1m
	Listen    string       `yaml:"listen"`     // webhook + /healthz, e.g. ":8080"; empty = no HTTP
	State     string       `yaml:"state"`      // directory for the SQLite store and the verify hold file
	FixersDir string       `yaml:"fixers_dir"` // where remedy-fixer-<plugin> executables are looked up first (then PATH)
	Ledger    LedgerConfig `yaml:"ledger"`
	// Consistency: symptom / action consistency before a PR (nil = off).
	Consistency *ConsistencyConfig `yaml:"consistency,omitempty"`
	// Gate: lab bypass (lab only), per-op precision.
	Gate GateConfig `yaml:"gate,omitempty"`
	// Regression: closed incidents → replay fixtures (design §6.10; nil = off).
	Regression *RegressionConfig `yaml:"regression,omitempty"`
	// Trace: every diagnosis's inputs and outputs, for `remedy replay` (trace.go, design §6.27; nil = off).
	Trace *TraceConfig `yaml:"trace,omitempty"`
	// RestartLimit: the repeat-fix limit and the restart intensity (restartcfg.go, design §6.31; nil = off).
	RestartLimit *RestartLimitConfig `yaml:"restart_limit,omitempty"`
	// Pipeline: the order of the diagnosis stages (pipeline.go, architecture v2 §4; nil = today's order).
	Pipeline *PipelineConfig `yaml:"pipeline,omitempty"`
	// Supervise: per-kind bounds of the supervised plugin calls (supervise.go, design §6.28; nil = the defaults).
	Supervise *SuperviseConfig `yaml:"supervise,omitempty"`
	// HorizontalScan: after a verified fix, check the other workloads for the same defect (design §6.9; nil = off).
	HorizontalScan *HorizontalScanConfig `yaml:"horizontal_scan,omitempty"`
	// LiveActions / FreeRepair: the AI acts with an operator's permissions (synthetic data only; liveops.go, design
	// §6.42). nil = off.
	LiveActions *LiveActionsConfig `yaml:"live_actions,omitempty"`
	FreeRepair  *FreeRepairConfig  `yaml:"free_repair,omitempty"`
	// ObsGap: which side an absent SLI is wrong on; definition-side changes (design §6.11; nil = off).
	ObsGap *ObsGapConfig `yaml:"observability_gap,omitempty"`
	// Mode (required, no default): "report-only" = intake + diagnosis + record only: the proposer, the
	// fixer plugins and the forge are never built or called (no PR, no comment) — the safe start;
	// "pr" = the full loop (branches + PRs in the configured repos, never merged by remedy).
	Mode string `yaml:"mode"`
	// Reports: directory for the per-incident Markdown reports (required in report-only mode; in PR mode optional:
	// a report for each incident that ends report-only after the proposer, e.g. a change the fixer plugin refused).
	Reports string `yaml:"reports"`
	// Language of every generated text (reports, PR titles / bodies, issue drafts, runbook drafts, reasons):
	// zh (default), ja or en. Model prose stays as the model wrote it; the AI prompt asks for this language
	// only when it is set. Fixer plugins inherit it (REMEDY_LANGUAGE).
	Language string `yaml:"language,omitempty"`
	// DataClass: what data this instance sees — synthetic (zoo / test beds) | personal (the user's own clusters) |
	// production (the default). A component's own data class may not be wider (tier.go).
	DataClass string `yaml:"data_class,omitempty"`
	// ActionPolicy: the action policy tier (tier.go; default = the policy as it is, lab = LAB ONLY).
	ActionPolicy ActionPolicyConfig `yaml:"action_policy,omitempty"`
	// SafetyPolicy: every safety rule's parameters in one versioned section (policycfg.go; nil = the old keys and the
	// defaults).
	SafetyPolicy *SafetyPolicyConfig `yaml:"safety_policy,omitempty"`
	// Vocab: the where vocabulary — "" / v1 (the default: as it has been) or v0.2 (the taxonomy contract v0.2: the
	// place admission, the conclusion field culprit_object, constraint objects never stray_object, one drift table) or
	// v0.3 (v0.2 plus the place node_component: a node / control-plane system component, reported).
	// Off, the prompt, the parsing and every decision are byte for byte as before.
	Vocab string `yaml:"vocab,omitempty"`
	// Domain: domain diagnosis (domain.go): a triage before the AI diagnosis and the experts of the triaged domains;
	// nil = off (the AI diagnosis exactly as before).
	Domain *DomainConfig  `yaml:"domain,omitempty"`
	AI     *AIConfig      `yaml:"ai"`
	Extra  map[string]any `yaml:",inline"`

	// PR scope (scope.go): propose switches.
	Propose ProposeConfig `yaml:"propose"`

	dir  string           // directory of the config file: relative paths resolve against it
	logs *kubelogs.Reader // logsReader
}

// Modes.
const (
	ModePR         = "pr"
	ModeReportOnly = "report-only"
)

// AIConfig: the AI diagnoser behind the rule engine (design §4.2). Everything it concludes passes the
// accuracy gate (ledger) before it may lead to a PR; without a ledger it is report-only.
type AIConfig struct {
	Model string `yaml:"model"` // pinned model id
	// Command: a plain-text model command (prompt on stdin, answer on stdout; "--model <id>" and
	// "<system_flag> <system prompt>" are appended), e.g. [python3, /opt/remedy/ollama-model.py].
	// Empty = the claude CLI with the pinned model.
	Command    []string `yaml:"command,omitempty"`
	SystemFlag string   `yaml:"system_flag,omitempty"` // default --system
	Timeout    Duration `yaml:"timeout"`               // per model call; default 5m
	Budget     float64  `yaml:"budget,omitempty"`      // USD per process (claude CLI only; it reports cost)
	MaxTurns   int      `yaml:"max_turns"`             // default 10
	MaxQueries int      `yaml:"max_queries"`           // per diagnosis; default 16
	// TemplateFixes: what becomes of a fix whose values the model filled in (fix templates other than restore-probe):
	// pr (default) proposes it; suggest only writes it into the report, a human decides.
	TemplateFixes string `yaml:"template_fixes,omitempty"`
	// RunsDir: write every AI diagnosis run (turns: the model's replies, the queries with their results, the claims
	// with the platform's re-check) as <dir>/<symptom id>-<time>.json, to trace a miss later. "" = not kept.
	RunsDir string `yaml:"runs_dir,omitempty"`
	// EvidenceTrace: record in each run which context documents the prompt held (names and lengths only) and which the
	// model mentioned (context_docs, prompt_labels, cited_docs). Observation only: false removes the fields and
	// changes nothing else. nil = true.
	EvidenceTrace *bool `yaml:"evidence_trace,omitempty"`
	// MaxQueryLen: longest query the model may send (default 600 chars).
	MaxQueryLen int `yaml:"max_query_len"`
	// SeriesText: series (with labels) shown per query result (default 5; 0 = the default).
	SeriesText int `yaml:"series_text"`
	// MaxPerDay: AI diagnoses per UTC day; 0 = no limit. Beyond it incidents wait for the next day.
	MaxPerDay int `yaml:"max_per_day"`
	// BudgetPerDay: USD of all AI models per UTC day; 0 = none. Like max_per_day it counts every process's calls
	// (store + ledger: usage.go). Only models that report cost (the claude CLI) spend.
	BudgetPerDay float64  `yaml:"budget_per_day,omitempty"`
	Sources      []string `yaml:"sources"` // what the AI may query (read-only); prometheus sources only
	// Escalate: a second (stronger) model for the incidents the first one cannot settle (escalate.go).
	Escalate *EscalateConfig `yaml:"escalate,omitempty"`
}

func (a *AIConfig) maxQueryLen() int {
	if a.MaxQueryLen > 0 {
		return a.MaxQueryLen
	}
	return 600
}

func (a *AIConfig) seriesText() int {
	if a.SeriesText > 0 {
		return a.SeriesText
	}
	return 5
}

// ReportOnly: the loop never proposes.
func (c *Config) ReportOnly() bool { return c.Mode == ModeReportOnly }

// LedgerRepo: ledger.repo resolved (absolute path = local git repo, owner/name = GitHub).
func (c *Config) LedgerRepo() string {
	repo := c.Ledger.Repo
	if repo != "" && (!strings.Contains(repo, "/") || strings.HasPrefix(repo, ".")) {
		repo = c.Path(repo)
	}
	return repo
}

type SourceConfig struct {
	Type            string   `yaml:"type"` // prometheus
	URL             string   `yaml:"url"`
	Timeout         Duration `yaml:"timeout"`
	BearerTokenFile string   `yaml:"bearer_token_file,omitempty"`
}

type IntakeConfig struct {
	Alerts *AlertsConfig `yaml:"alerts"`
	Review *ReviewConfig `yaml:"review"`
	// Merge: re-flap merge (storm.go; A5 step 4; nil = off).
	Merge *IntakeMergeConfig `yaml:"merge,omitempty"`
	// Storm: batching under an alert storm (storm.go; A5 step 5; nil = off).
	Storm *IntakeStormConfig `yaml:"storm,omitempty"`
}

type AlertsConfig struct {
	Source   string `yaml:"source"`
	Selector string `yaml:"selector,omitempty"`
	// Settle: an alert is diagnosed only once it has been firing this long (and still fires): alerts
	// that clear on their own within minutes cost no diagnosis. Default 0: diagnose at once.
	Settle               Duration `yaml:"settle,omitempty"`
	intake.MappingConfig `yaml:",inline"`
}

// RecentChangeConfig: where the recent-change context reads kube-state-metrics.
type RecentChangeConfig struct {
	Source   string   `yaml:"source"`             // a prometheus source
	Lookback Duration `yaml:"lookback,omitempty"` // default 2h
	// MinHealthy: several earlier images in the window → the previous version is the last one that ran ready this
	// long (default 10m).
	MinHealthy Duration `yaml:"min_healthy,omitempty"`
	// SyncWindow: how long after a repository commit the rollout it causes may start (the gitops controller's sync
	// delay; default 5m). A later rollout is not taken as the commit's.
	SyncWindow Duration `yaml:"sync_window,omitempty"`
	// BaselineMarkers: lines that mark a commit of the gitops repository as a reset to a known baseline ("{namespace}" =
	// the target's namespace): the newest such commit before the symptom cuts the repository history and the lookback
	// (context/workloadspec/baseline.go). Needs workload_spec. Empty = off.
	BaselineMarkers []string `yaml:"baseline_markers,omitempty"`
	// RevivedReplicaSets: a ReplicaSet scaled up again (a rollout to a pod template the workload ran before reuses its
	// old ReplicaSet, whose creation time is old) is also a rollout of the commit before it (recentchange/revived.go;
	// two more read-only queries per workload looked at). Default off.
	RevivedReplicaSets bool `yaml:"revived_replicasets,omitempty"`
}

// SignalsConfig: where the signals context reads the request rate and the kubelet probe results.
type SignalsConfig struct {
	Source string `yaml:"source"` // a prometheus source
	// Requests: the request-rate query of a workload; $selector = namespace + the workload's pods, $window = Window.
	// Default sum(rate(http_requests_total{$selector}[$window])).
	Requests    string   `yaml:"requests,omitempty"`
	Window      Duration `yaml:"window,omitempty"`       // default 5m
	Baseline    Duration `yaml:"baseline,omitempty"`     // default 1h: the window whose busiest minute is "usual"
	Gap         Duration `yaml:"gap,omitempty"`          // default 15m: the baseline ends this long before the symptom
	ProbeWindow Duration `yaml:"probe_window,omitempty"` // default 10m
}

// DBStateConfig: where the db_state context reads the postgres-exporter metrics (deploy/postgres-exporter-queries.yaml).
type DBStateConfig struct {
	Source string `yaml:"source"` // a prometheus source
	// Selector: label matchers of the exporter's series; $namespace = the symptom target's namespace. Default
	// namespace="$namespace".
	Selector string   `yaml:"selector,omitempty"`
	Baseline Duration `yaml:"baseline,omitempty"` // default 2h: constraints / triggers are compared with this long before
	Window   Duration `yaml:"window,omitempty"`   // default 10m: rollbacks / deadlocks are counted over this window
	// SeqLow: a sequence with less than this share of its range left is reported (default 0.2).
	SeqLow float64 `yaml:"seq_low,omitempty"`
}

// ActivityConfig: where and how the activity context finds the target's own work metrics (by convention, see
// context/activity).
type ActivityConfig struct {
	Source     string   `yaml:"source"`               // a prometheus source
	Errors     string   `yaml:"errors,omitempty"`     // regex over counter names (default activity.DefaultErrors)
	Throughput string   `yaml:"throughput,omitempty"` // default activity.DefaultThroughput
	Lag        string   `yaml:"lag,omitempty"`        // backlog gauges, default activity.DefaultLag
	Exclude    string   `yaml:"exclude,omitempty"`    // names never looked at (default: infrastructure)
	Baseline   Duration `yaml:"baseline,omitempty"`   // default 1h
	Gap        Duration `yaml:"gap,omitempty"`        // default 15m
	MaxMetrics int      `yaml:"max_metrics,omitempty"`
	// Intake: counter pairs for "intake vs processing" (see activity.IntakePair); omitted = no such fact.
	Intake []IntakePairConfig `yaml:"intake,omitempty"`
}

// IntakePairConfig: the counter of work arriving, the counter of work completed (the target's own), and optional label
// matchers (`app="x"`) that narrow the inflow series.
type IntakePairConfig struct {
	Inflow  string `yaml:"inflow"`
	Outflow string `yaml:"outflow"`
	Select  string `yaml:"select,omitempty"`
}

// SiblingsConfig: where and how the siblings context finds other workloads' error and throughput counters.
type SiblingsConfig struct {
	Source string `yaml:"source"` // a prometheus source
	// Errors / Throughput: regular expressions over counter names (anchored); defaults siblings.DefaultErrors /
	// DefaultThroughput.
	Errors     string   `yaml:"errors,omitempty"`
	Throughput string   `yaml:"throughput,omitempty"`
	Exclude    string   `yaml:"exclude,omitempty"`  // counters never looked at (default siblings.DefaultExclude: infrastructure)
	Window     Duration `yaml:"window,omitempty"`   // minimum error window, default 5m (reaches back to the symptom start)
	Baseline   Duration `yaml:"baseline,omitempty"` // default 1h: the window whose median minute is the usual rate
	Gap        Duration `yaml:"gap,omitempty"`      // default 15m: "before" / the baseline end this long before the start
	MaxMetrics int      `yaml:"max_metrics,omitempty"`
}

// LogsConfig: how container logs are read (kubectl get pods / kubectl logs only; a read-only kubeconfig, never the
// default one).
type LogsConfig struct {
	Kubeconfig string   `yaml:"kubeconfig"`
	Context    string   `yaml:"context,omitempty"`
	Kubectl    string   `yaml:"kubectl,omitempty"`
	Timeout    Duration `yaml:"timeout,omitempty"`
	Tail       int      `yaml:"tail,omitempty"`  // lines per container read (default 50)
	Lines      int      `yaml:"lines,omitempty"` // lines per container in the document (default 15)
	// AI: the model may query the logs (source "logs"; log claims alone never accept a hypothesis). Default true.
	AI *bool `yaml:"ai,omitempty"`
}

// ExternalActorsConfig: remedy.yaml `external_actors:`.
type ExternalActorsConfig struct {
	Kubeconfig string   `yaml:"kubeconfig"`
	Context    string   `yaml:"context,omitempty"`
	Kubectl    string   `yaml:"kubectl,omitempty"`
	Timeout    Duration `yaml:"timeout,omitempty"`
	Kinds      []string `yaml:"kinds"`
}

// DbObserveConfig: remedy.yaml `db_observe:`.
type DbObserveConfig struct {
	Command []string `yaml:"command"`
	Timeout Duration `yaml:"timeout,omitempty"`
	// FreeSQL / Raw: role-parity for a SYNTHETIC data class only (the config is refused otherwise): the model may write
	// its own read-only statement (pg:sql:<select ...>) like an on-call engineer with a read-only role; literals in query
	// texts are not masked and the caps are higher. The role must be read-only; the session is read-only and bounded.
	FreeSQL bool `yaml:"free_sql,omitempty"`
	Raw     bool `yaml:"raw,omitempty"`
}

// KubeObjectsConfig: remedy.yaml `kube_objects:`.
type KubeObjectsConfig struct {
	Kubeconfig string   `yaml:"kubeconfig"`
	Context    string   `yaml:"context,omitempty"`
	Kubectl    string   `yaml:"kubectl,omitempty"`
	Timeout    Duration `yaml:"timeout,omitempty"`
	// ExtraKinds: more readable kinds, e.g. custom resources (podchaos.chaos-mesh.org). Never Secrets or ConfigMaps.
	ExtraKinds []string `yaml:"extra_kinds,omitempty"`
	// Broad / Raw: role-parity reads for a SYNTHETIC data class only (the config is refused otherwise): any kind an
	// on-call engineer could kubectl get (ConfigMaps, nodes, namespace "_" = cluster-wide; never Secrets), lines not cut.
	Broad bool `yaml:"broad,omitempty"`
	Raw   bool `yaml:"raw,omitempty"`
}

// TracesConfig: remedy.yaml `traces:`.
type TracesConfig struct {
	Type    string   `yaml:"type"` // jaeger | tempo
	URL     string   `yaml:"url"`
	Timeout Duration `yaml:"timeout,omitempty"` // per request, default 10s
	Window  Duration `yaml:"window,omitempty"`  // traces this long before the evaluation time (default 5m)
	Limit   int      `yaml:"limit,omitempty"`   // traces per query (default 200)
	// AI: the model may query traces (source "traces"). Default true.
	AI *bool `yaml:"ai,omitempty"`
}

// tracesSource: the configured trace source (nil = none).
func (c *Config) tracesSource() *traces.Source {
	t := c.Traces
	if t == nil {
		return nil
	}
	to := time.Duration(t.Timeout)
	if to <= 0 {
		to = 10 * time.Second
	}
	hc := &http.Client{Timeout: to}
	var b traces.Backend = &traces.Jaeger{URL: t.URL, Client: hc}
	if t.Type == "tempo" {
		b = &traces.Tempo{URL: t.URL, Client: hc}
	}
	return &traces.Source{B: b, Window: time.Duration(t.Window), Limit: t.Limit}
}

func (c *Config) checkTraces() error {
	t := c.Traces
	if t == nil {
		return nil
	}
	if t.Type != "jaeger" && t.Type != "tempo" {
		return fmt.Errorf("traces.type %q (jaeger | tempo)", t.Type)
	}
	if u, err := url.Parse(t.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("traces.url must be an http(s) URL")
	}
	if t.Limit < 0 || t.Limit > 2000 {
		return fmt.Errorf("traces.limit %d (0–2000)", t.Limit)
	}
	return nil
}

// logsReader: one reader per process (the context provider and the AI source share its short cache).
func (c *Config) logsReader() *kubelogs.Reader {
	if c.logs == nil && c.Logs != nil {
		l := c.Logs
		c.logs = &kubelogs.Reader{Tail: l.Tail, F: kubelogs.Kubectl{Bin: l.Kubectl, Kubeconfig: c.Path(l.Kubeconfig), Context: l.Context,
			Timeout: time.Duration(l.Timeout)}}
	}
	return c.logs
}

// KubeStateConfig: how the kube_state context reaches the Kubernetes API (kubectl get only; give it a kubeconfig
// whose identity may only get / list: a read-only ServiceAccount).
type KubeStateConfig struct {
	Kubeconfig string   `yaml:"kubeconfig"`         // required: never the user's default config
	Context    string   `yaml:"context,omitempty"`  // kubeconfig context (default: its current one)
	Timeout    Duration `yaml:"timeout,omitempty"`  // per API call, default 20s
	Lookback   Duration `yaml:"lookback,omitempty"` // a Service / NetworkPolicy change this long before the symptom counts as recent (default 2h)
	Kubectl    string   `yaml:"kubectl,omitempty"`  // the kubectl binary (default: kubectl on PATH)
	// Appliers: field managers that apply the gitops repository; writes by any other manager (except IgnoreManagers)
	// to fields the repository does not declare are out-of-band drift (kubestate/drift_owned.go). Default
	// kubestate.DefaultAppliers: GitOps controllers only (Argo CD, Flux) — an environment that deploys with kubectl apply
	// or the helm CLI names that manager here (a warning is logged when no write comes from a configured applier).
	Appliers []string `yaml:"appliers,omitempty"`
	// IgnoreManagers: the cluster's own writers (default kubestate.DefaultIgnoredManagers).
	IgnoreManagers []string `yaml:"ignore_managers,omitempty"`
	// Without: evidence parts to leave out, to compare runs with and without them on the same build: "blocked" (why
	// pods do not start), "strays" (objects the repository does not declare). Empty = everything.
	Without []string `yaml:"without,omitempty"`
}

type ReviewConfig struct {
	Every Duration `yaml:"every"`
}

// RepoConfig: a target repo (used by the forge / propose wiring).
type RepoConfig struct {
	Forge         string `yaml:"forge"` // localgit | github
	Path          string `yaml:"path,omitempty"`
	URL           string `yaml:"url,omitempty"`
	DefaultBranch string `yaml:"default_branch,omitempty"`
}

// LedgerConfig: the experience data repo (forge repo id: absolute path = local git, owner/name = GitHub).
type LedgerConfig struct {
	Repo string `yaml:"repo"`
	// Cases: every outcome is recorded with its case — the symptom as the diagnoser saw it (with the context
	// providers' facts), marked with the instance's data_class — so experience migration can draft and validate rules
	// offline from the platform's own facts (remedy learn --evidence symptom). Default off: outcomes only.
	Cases bool `yaml:"cases,omitempty"`
}

type Limits struct {
	PRsPerRepoPerDay int `yaml:"prs_per_repo_per_day"`
}

type VerifyConfig struct {
	Hold      Duration `yaml:"hold"`   // override every spec's hold (lab / tests)
	Within    Duration `yaml:"within"` // override every spec's within (lab / tests)
	HoldState string   `yaml:"hold_state,omitempty"`

	// Defaults: per-category verify spec templates for proposals whose diagnosis has none (scope.go).
	Defaults map[string]contract.VerifySpec `yaml:"defaults,omitempty"`
	// Fallback: the generic check for a proposal that has no verify spec from its diagnosis or Defaults — the
	// triggering alert stops firing, plus the workload health check (scope.go). nil = off: no PR, as before.
	Fallback *VerifyFallback `yaml:"fallback,omitempty"`
	// Mitigation: verify spec templates for mitigations whose diagnosis has none (AI), keyed by op
	// (rollback, scale-out, set-resources) or "*" for any op (design §6.7). Always Mitigation: true;
	// within / hold default to the short mitigation window.
	Mitigation map[string]contract.VerifySpec `yaml:"mitigation,omitempty"`
	// Trigger: the post-action check — an alert-born incident is resolved only once its alert stopped firing
	// too (verify.Verifier.Trigger). Default off.
	Trigger bool `yaml:"trigger,omitempty"`
	// WorkloadHealth: a root fix of a Kubernetes workload is resolved only while the workload has no other symptom
	// (restarts, containers waiting in a failure state, other alerts for its pods / itself; verify.Health, design
	// §6.3). Default: on when trigger is on. HealthWindow: the restart window (default 5m, capped at the time since
	// the fix went live).
	WorkloadHealth *bool    `yaml:"workload_health,omitempty"`
	HealthWindow   Duration `yaml:"health_window,omitempty"`
	// RegressionWatch: new alerts in the namespace after a fix went live, held for the hold window → regressed, and
	// a revert of the fix is proposed through the normal gates (design §6.3). Default: on when trigger is on.
	RegressionWatch *bool `yaml:"regression_watch,omitempty"`
	// RegressionLagAware: the regression watch tells the original fault's lag from a regression (verifycheck
	// regressionlag.go): pre-existing = pending or firing up to the merge, a revert-change's upstream workload is
	// own too, and a new SLO burn alert waits out RegressionLag after the fix went live (not resolved meanwhile)
	// before it counts. Default off.
	RegressionLagAware bool `yaml:"regression_lag_aware,omitempty"`
	// RevertCause: a resolved revert-change records a check of the cause (verified cause, cure cause_removed) when the
	// culprit commit's change is gone from the live workload, field by field (revertcause.go). Needs kube_state and
	// workload_spec. Default: on when both are configured (2026-12-17, defaults.go); false turns it off. Off = as
	// before: a revert-change never has a cause check.
	RevertCause bool `yaml:"-"`
	// RevertCauseSet: revert_cause as written (nil = not written: the default above).
	RevertCauseSet *bool `yaml:"revert_cause,omitempty"`
	// RevertReview: the regression watch's reverts are reviewed a settle period after the revert went live (design
	// §6.41, revertreview.go): new alerts still firing or the incident's own symptom back → the revert was wrong, the
	// verdict goes to the ledger and the fix may be proposed again (once). nil = off. Needs the regression watch.
	RevertReview *RevertReviewConfig `yaml:"revert_review,omitempty"`
	// RegressionLag: that lag period (default 6m; only with regression_lag_aware).
	RegressionLag Duration `yaml:"regression_lag,omitempty"`
	// Discriminating: a verify query that already held at detection (before the fix went live) is not counted as
	// evidence: left out of the outcome's verified checks, said in its note. And a runtime_config proposal whose verify
	// default would be borrowed from another category (crash_loop_bad_config: restarts == 0, true for a fault that
	// never restarts anything) gets the triggering alert's recovery as its default instead (alert-born symptoms; the
	// borrowed default's source / within / hold). A category's own default still wins. Default off.
	Discriminating bool `yaml:"discriminating,omitempty"`
	// Cure: a resolution records what it rests on (outcome cure): cause_removed (a cause check held) or rollout (the
	// fix replaced the target's pods, nothing checked the cause). Default: on (2026-12-17, defaults.go); false turns it
	// off (no cure recorded, as before).
	Cure bool `yaml:"-"`
	// CureSet: cure as written (nil = not written: the default above).
	CureSet *bool `yaml:"cure,omitempty"`
}

// RevertReviewConfig: verify.revert_review. Settle: how long the revert is live before the alerts are watched, and
// how long they are watched (default 10m: the review decides two settle periods after the revert went live).
type RevertReviewConfig struct {
	Settle Duration `yaml:"settle,omitempty"`
}

// RegressionOn: the regression watch is on (explicit, else with the trigger check).
func (v VerifyConfig) RegressionOn() bool {
	if v.RegressionWatch != nil {
		return *v.RegressionWatch
	}
	return v.Trigger
}

// regressionWatch: the regression watch as configured (off: the zero value, the watch as it always was).
func (v VerifyConfig) regressionWatch() verifycheck.Regression {
	return verifycheck.Regression{LagAware: v.RegressionLagAware, Lag: time.Duration(v.RegressionLag)}
}

// HealthOn: the workload health check is on (explicit, else with the trigger check).
func (v VerifyConfig) HealthOn() bool {
	if v.WorkloadHealth != nil {
		return *v.WorkloadHealth
	}
	return v.Trigger
}

// ConsistencyConfig: symptom / action consistency before a PR (propose.Consistency). The built-in checks
// (kube-state-metrics + cAdvisor) run against source; checks replaces them per signal (memory | cpu | probe).
type ConsistencyConfig struct {
	Source string                           `yaml:"source"`
	Checks map[string][]propose.SignalCheck `yaml:"checks,omitempty"`
}

// GateConfig: the gates around PRs besides the per-category accuracy gate.
type GateConfig struct {
	// LabBypass: LAB ONLY (lab.go).
	LabBypass bool `yaml:"lab_bypass,omitempty"`
	// ExcludeRolloutCures: in the accuracy gate, a resolved PR whose outcome says cure rollout with no cause check
	// (verify.cure) is not counted as accurate (gate.AccurateStrict). Default off.
	ExcludeRolloutCures bool `yaml:"exclude_rollout_cures,omitempty"`
	// OpPrecision: per-op precision (gate.OpPrecision); nil = off. Needs the ledger.
	OpPrecision *OpPrecisionConfig `yaml:"op_precision,omitempty"`
	// ColdStart: the accuracy gate's cold start (coldstart.go; alias safety_policy.accuracy_gate.cold_start): a model
	// conclusion stopped only for too few samples whose fix reverts the platform-found commit becomes a low-trust draft
	// PR. Off = as before.
	ColdStart bool `yaml:"cold_start,omitempty"`
}

type OpPrecisionConfig struct {
	Window     int     `yaml:"window,omitempty"`      // default 20
	MinSamples int     `yaml:"min_samples,omitempty"` // default 5
	Threshold  float64 `yaml:"threshold,omitempty"`   // default 0.5
}

// consistency: the configured checker (nil = off).
func (c *Config) consistency(srcs port.Sources) *propose.Consistency {
	cc := c.Consistency
	if cc == nil {
		return nil
	}
	checks := propose.DefaultConsistency(cc.Source)
	for k, v := range cc.Checks {
		checks[k] = v
	}
	return &propose.Consistency{Sources: srcs, Checks: checks}
}

// RegressionConfig: incident → regression fixture capture (internal/regress).
type RegressionConfig struct {
	Dir string `yaml:"dir"`
	// DataClass: synthetic (zoo / test beds) | personal (the user's own clusters). Required: an instance that
	// watches company systems must not turn this on — company data never goes into a fixture.
	DataClass string `yaml:"data_class"`
	Instance  string `yaml:"instance,omitempty"` // a name for the fixtures' origin
	// Gitops: include the target application's gitops tree (default true; needs workload_repos).
	Gitops *bool `yaml:"gitops,omitempty"`
}

// HorizontalScanConfig: the horizontal scan (internal/scan).
type HorizontalScanConfig struct {
	Source      string   `yaml:"source,omitempty"`       // a prometheus source for the metric checks ("" = manifest checks only)
	Scope       string   `yaml:"scope,omitempty"`        // repo (default) | namespace
	Reports     string   `yaml:"reports,omitempty"`      // default <state>/scan
	OpenPRs     bool     `yaml:"open_prs,omitempty"`     // LAB ONLY (lab: true, mode pr): findings become incidents → normal propose path
	MemoryFloor string   `yaml:"memory_floor,omitempty"` // default 32Mi
	NearLimit   float64  `yaml:"near_limit,omitempty"`   // default 0.85
	Throttled   float64  `yaml:"throttled,omitempty"`    // default 0.25
	Window      Duration `yaml:"window,omitempty"`       // default 1h
}

// Duration accepts Go durations plus d / w.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Value == "" {
		*d = 0
		return nil
	}
	v, err := verify.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

// LoadConfig reads and checks remedy.yaml.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := checkRemoved(b); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.dir, err = filepath.Abs(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.Language != "" {
		l, _ := i18n.Parse(c.Language) // checked
		i18n.Set(l)
	}
	c.warnUnverified(slog.Default()) // switches.go
	return &c, nil
}

// removedOptions: options that were removed (architecture v2 step 6). Other unknown keys are ignored, but a config
// that still sets one of these is refused: it asks for a behaviour the platform no longer has.
var removedOptions = []struct{ section, key, why string }{
	{"", "fixes_2026_12_14", "removed 2026-12-15: its parts origin, stray_over_drift, drift_memory, stray_cluster, upstream_facts and resync_cause are always on; revert_only_cause is now action_policy.revert_only_cause"},
	{"ai", "challenge", "removed 2026-12-15: in evaluation the independent reviewer blocked 98% of correct conclusions"},
	{"recent_change", "config_refs", "removed 2026-12-15: the single-switch examination showed no reduction of overreach"},
	{"recent_change", "facts_only", "removed 2026-12-15: the single-switch examination showed no reduction of overreach"},
	{"ai", "samples", "removed 2026-12-16: majority voting over several model runs raised agreement but did not reduce wrong conclusions"},
	{"", "peer_diff", "removed 2026-12-16: the peer comparison stage never concluded in the fault zoo (it needs a repository-declared healthy side)"},
}

// checkRemoved: an error naming the first removed option the config sets (removedOptions).
func checkRemoved(b []byte) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil || len(doc.Content) == 0 {
		return nil // Decode above reports a bad document
	}
	top := doc.Content[0]
	for _, r := range removedOptions {
		if r.section == "" {
			if mappingValue(top, r.key) != nil {
				return fmt.Errorf("%s: option %s; remove it from the config", r.key, r.why)
			}
			continue
		}
		if sec := mappingValue(top, r.section); sec != nil && mappingValue(sec, r.key) != nil {
			return fmt.Errorf("%s.%s: option %s; remove it from the config", r.section, r.key, r.why)
		}
	}
	return nil
}

// mappingValue: the value of key in mapping node n (nil when n is not a mapping or has no such key).
func mappingValue(n *yaml.Node, key string) *yaml.Node {
	if n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// Path resolves a config-relative path.
func (c *Config) Path(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(c.dir, p)
}

func (c *Config) check() error {
	if err := c.applySafetyPolicy(); err != nil { // policycfg.go: first, the rest checks the mapped fields
		return err
	}
	c.applyDefaults() // defaults.go: after the mapping (safety_policy.revert_only_cause), before the checks
	if _, err := i18n.Parse(c.Language); err != nil {
		return err
	}
	if err := c.checkKnowledgePolicy(); err != nil { // knowledgepolicy.go
		return err
	}
	if err := c.checkTraces(); err != nil {
		return err
	}
	if err := c.checkCascade(); err != nil {
		return err
	}
	if c.Verify.RegressionLag < 0 || (c.Verify.RegressionLag != 0 && !c.Verify.RegressionLagAware) {
		return fmt.Errorf("verify.regression_lag: %s: needs regression_lag_aware: true and a positive duration", time.Duration(c.Verify.RegressionLag))
	}
	if err := c.checkDomain(); err != nil {
		return err
	}
	if err := c.checkLive(); err != nil { // liveops.go
		return err
	}
	for n, s := range c.Sources {
		if s.Type != "prometheus" {
			return fmt.Errorf("source %s: type %q (supported: prometheus)", n, s.Type)
		}
		if s.URL == "" {
			return fmt.Errorf("source %s: url is required", n)
		}
	}
	if a := c.Intake.Alerts; a != nil {
		if _, ok := c.Sources[a.Source]; !ok {
			return fmt.Errorf("intake.alerts.source %q is not a source", a.Source)
		}
	}
	if rc := c.RecentChange; rc != nil {
		if _, ok := c.Sources[rc.Source]; !ok {
			return fmt.Errorf("recent_change.source %q is not a source", rc.Source)
		}
		if rc.Lookback < 0 {
			return fmt.Errorf("recent_change.lookback: negative")
		}
	}
	if sg := c.Signals; sg != nil {
		if _, ok := c.Sources[sg.Source]; !ok {
			return fmt.Errorf("signals.source %q is not a source", sg.Source)
		}
		if sg.Window < 0 || sg.Baseline < 0 || sg.Gap < 0 || sg.ProbeWindow < 0 {
			return fmt.Errorf("signals: negative duration")
		}
		if sg.Requests != "" && !strings.Contains(sg.Requests, "$selector") {
			return fmt.Errorf("signals.requests must use $selector (the target's pods)")
		}
	}
	if db := c.DBState; db != nil {
		if _, ok := c.Sources[db.Source]; !ok {
			return fmt.Errorf("db_state.source %q is not a source", db.Source)
		}
		if db.Baseline < 0 || db.Window < 0 || db.SeqLow < 0 || db.SeqLow > 1 {
			return fmt.Errorf("db_state: negative duration or seq_low outside 0..1")
		}
		if db.Selector != "" && !strings.Contains(db.Selector, "$namespace") {
			return fmt.Errorf("db_state.selector must use $namespace")
		}
	}
	if ac := c.Activity; ac != nil {
		if _, ok := c.Sources[ac.Source]; !ok {
			return fmt.Errorf("activity.source %q is not a source", ac.Source)
		}
		if ac.Baseline < 0 || ac.Gap < 0 || ac.MaxMetrics < 0 {
			return fmt.Errorf("activity: negative duration or max_metrics")
		}
		for _, pat := range []string{ac.Errors, ac.Throughput, ac.Lag, ac.Exclude} {
			if _, err := regexp.Compile(pat); err != nil {
				return fmt.Errorf("activity: %w", err)
			}
		}
		for _, ip := range ac.Intake {
			if err := (activity.IntakePair{Inflow: ip.Inflow, Outflow: ip.Outflow, Select: ip.Select}).Valid(); err != nil {
				return fmt.Errorf("activity: %w", err)
			}
		}
	}
	if sb := c.Siblings; sb != nil {
		if _, ok := c.Sources[sb.Source]; !ok {
			return fmt.Errorf("siblings.source %q is not a source", sb.Source)
		}
		if sb.Window < 0 || sb.Baseline < 0 || sb.Gap < 0 || sb.MaxMetrics < 0 {
			return fmt.Errorf("siblings: negative value")
		}
		for _, re := range []string{sb.Errors, sb.Throughput, sb.Exclude} {
			if _, err := regexp.Compile(re); err != nil {
				return fmt.Errorf("siblings: pattern %q: %w", re, err)
			}
		}
	}
	if l := c.Logs; l != nil {
		if l.Kubeconfig == "" {
			return fmt.Errorf("logs.kubeconfig is required (a read-only identity; the default kubeconfig is never used)")
		}
		if l.Tail < 0 || l.Lines < 0 || l.Tail > 1000 || l.Timeout < 0 {
			return fmt.Errorf("logs: tail 0..1000, lines and timeout not negative")
		}
	}
	if x := c.ExternalActors; x != nil {
		if x.Kubeconfig == "" || len(x.Kinds) == 0 {
			return fmt.Errorf("external_actors: kubeconfig (a read-only identity) and kinds are required")
		}
		if err := kubeobj.CheckExtra(x.Kinds); err != nil {
			return fmt.Errorf("external_actors.kinds: %w", err)
		}
	}
	if d := c.DbObserve; d != nil && (d.FreeSQL || d.Raw) && c.dataClass() != DataSynthetic {
		return fmt.Errorf("db_observe.free_sql / raw need data_class: synthetic (an instance with real data keeps the fixed queries and the masking)")
	}
	if k := c.KubeObjects; k != nil && (k.Broad || k.Raw) && c.dataClass() != DataSynthetic {
		return fmt.Errorf("kube_objects.broad / raw need data_class: synthetic (an instance with real data keeps the kind list and the line cut)")
	}
	if d := c.DbObserve; d != nil && (len(d.Command) == 0 || d.Command[0] == "") {
		return fmt.Errorf("db_observe.command is required (the connection prefix of a read-only role; the model never supplies SQL)")
	}
	if k := c.KubeObjects; k != nil {
		if k.Kubeconfig == "" {
			return fmt.Errorf("kube_objects.kubeconfig is required (a read-only identity; the default kubeconfig is never used)")
		}
		if err := kubeobj.CheckExtra(k.ExtraKinds); err != nil {
			return err
		}
	}
	if ks := c.KubeState; ks != nil {
		if ks.Kubeconfig == "" {
			return fmt.Errorf("kube_state.kubeconfig is required (a read-only identity; the default config is never used)")
		}
		if ks.Timeout < 0 || ks.Lookback < 0 {
			return fmt.Errorf("kube_state: negative duration")
		}
		for _, w := range ks.Without {
			if w != "blocked" && w != "strays" {
				return fmt.Errorf("kube_state.without: %q is not one of blocked, strays", w)
			}
		}
	}
	if _, _, err := c.Live(); err != nil {
		return err
	}
	switch c.Mode {
	case "":
		return fmt.Errorf("mode is required: report-only (start here: diagnoses and reports, never writes anything) or pr (opens PRs)")
	case ModePR:
	case ModeReportOnly:
		if c.Reports == "" {
			return fmt.Errorf("mode report-only: reports (directory for the reports) is required")
		}
		if r := c.LedgerRepo(); r != "" && !filepath.IsAbs(r) {
			return fmt.Errorf("mode report-only: ledger.repo %q must be a local git repository (a path), not a forge repo", c.Ledger.Repo)
		}
	default:
		return fmt.Errorf("mode %q (want pr | report-only)", c.Mode)
	}
	if a := c.AI; a != nil {
		if a.Model == "" {
			return fmt.Errorf("ai.model (pinned model id) is required")
		}
		if len(a.Sources) == 0 {
			return fmt.Errorf("ai.sources: name the sources the AI may query")
		}
		for _, n := range a.Sources {
			if _, ok := c.Sources[n]; !ok {
				return fmt.Errorf("ai.sources: %q is not a source", n)
			}
		}
		if a.MaxTurns < 0 || a.MaxQueries < 0 || a.MaxPerDay < 0 {
			return fmt.Errorf("ai: negative limits")
		}
		if !axisrules.ValidTemplateMode(a.TemplateFixes) {
			return fmt.Errorf("ai.template_fixes: %q (pr | suggest)", a.TemplateFixes)
		}
		if err := a.checkEscalate(); err != nil {
			return err
		}
	}
	if err := c.checkScope(); err != nil {
		return err
	}
	if err := c.checkExtra(); err != nil { // lab.go
		return err
	}
	if err := c.checkFixParts(); err != nil { // fixparts.go
		return err
	}
	if err := c.checkDifferential(); err != nil { // differential.go
		return err
	}
	if err := c.checkTrace(); err != nil { // trace.go
		return err
	}
	if err := c.checkSupervise(); err != nil { // supervise.go
		return err
	}
	if err := c.checkPipeline(); err != nil { // pipeline.go
		return err
	}
	if err := c.checkRestartLimit(); err != nil { // restartcfg.go
		return err
	}
	if err := c.checkIntakeBatching(); err != nil { // storm.go
		return err
	}
	if err := c.checkDeadLetter(); err != nil { // intakedl.go
		return err
	}
	if err := c.checkRecentCommit(); err != nil { // recentcommit.go
		return err
	}
	if err := c.checkDepLoc(); err != nil { // deploc.go
		return err
	}
	if err := c.checkObsGap(); err != nil { // obsgap.go
		return err
	}
	for i := range c.Manifests {
		m := &c.Manifests[i]
		if m.File == "" || m.Repo == "" {
			return fmt.Errorf("manifests[%d]: file and repo are required", i)
		}
		m.File, m.Root = c.Path(m.File), c.Path(m.Root)
	}
	for i, r := range c.Rules {
		c.Rules[i] = c.Path(r)
	}
	return c.checkKnowledge() // knowledge.go: after the rule directories are resolved
}

// Live: LiveAfter as (duration, manual).
func (c *Config) Live() (time.Duration, bool, error) {
	switch strings.TrimSpace(c.LiveAfter) {
	case "":
		return 0, false, nil
	case "manual":
		return 0, true, nil
	}
	d, err := verify.ParseDuration(c.LiveAfter)
	if err != nil {
		return 0, false, fmt.Errorf("live_after: %w", err)
	}
	return d, false, nil
}

// Sources: a registry by name (port.Sources).
type Sources map[string]port.Source

func (s Sources) Get(n string) (port.Source, bool) { src, ok := s[n]; return src, ok }

// BuildSources creates the configured sources.
func (c *Config) BuildSources() (Sources, map[string]*prometheus.Source, error) {
	out, proms := Sources{}, map[string]*prometheus.Source{}
	for n := range c.Sources {
		p, err := c.promSource(n)
		if err != nil {
			return nil, nil, err
		}
		out[n], proms[n] = p, p
	}
	return out, proms, nil
}

// promSource builds one configured source (read-only: GET /api/v1/query only) with extra options.
func (c *Config) promSource(n string, extra ...prometheus.Option) (*prometheus.Source, error) {
	s, ok := c.Sources[n]
	if !ok {
		return nil, fmt.Errorf("no source %q", n)
	}
	var opts []prometheus.Option
	if s.Timeout > 0 {
		opts = append(opts, prometheus.WithTimeout(time.Duration(s.Timeout)))
	}
	if s.BearerTokenFile != "" {
		tok, err := os.ReadFile(c.Path(s.BearerTokenFile))
		if err != nil {
			return nil, fmt.Errorf("source %s: %w", n, err)
		}
		opts = append(opts, prometheus.WithHeader("Authorization", "Bearer "+strings.TrimSpace(string(tok))))
	}
	return prometheus.New(n, s.URL, append(opts, extra...)...), nil
}

// Wiring: constructors for the parts owned by other workstreams (store, forge, proposer, ledger).
// cmd/remedy fills it; a nil constructor means the part is not available in this build.
type Wiring struct {
	Store    func(c *Config) (port.Store, error)
	Forge    func(c *Config) (port.Forge, error)
	Proposer func(c *Config, st port.Store, f port.Forge, srcs port.Sources) (Proposer, error)
	Ledger   func(c *Config) (port.Ledger, error) // optional
	// Diagnoser: optional override; default = the rule engine over c.Rules.
	Diagnoser func(c *Config, srcs port.Sources) (port.Diagnoser, error)
}

// Built: a server plus what the CLI needs around it.
type Built struct {
	Server  *Server
	Webhook *intake.Webhook
	Store   port.Store
	// DeadLetters: the intake's dead letters and unmapped counts (dead_letter; nil = off).
	DeadLetters *intake.DeadLetters
	// Parked: the incidents' dead-letter policy (dead_letter.max_failures; nil = off).
	Parked *deadletter.Policy
	// Storm: the storm state (intake.storm; nil = off).
	Storm   *cascade.Storm
	closers []func() error
}

// Close releases the store and the model's temp directory.
func (b *Built) Close() error {
	var first error
	for i := len(b.closers) - 1; i >= 0; i-- {
		if err := b.closers[i](); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// Build wires a server from the config. In report-only mode the forge, the proposer (fixer plugins)
// and the verifier are not built at all.
func Build(c *Config, w Wiring, log *slog.Logger) (*Built, error) {
	if log == nil {
		log = slog.Default()
	}
	srcs, proms, err := c.BuildSources()
	if err != nil {
		return nil, err
	}
	c.liveSources(srcs) // liveops.go: the exec source (synthetic only)
	b := &Built{}
	fail := func(err error) (*Built, error) { _ = b.Close(); return nil, err }
	var d Deps
	d.Log = log
	d.MaxAttempts = c.maxAttempts() // policycfg.go: 0 = DefaultMaxAttempts
	tr := c.tracer()                // trace.go: nil = off
	c.logPolicyTier(log)            // tier.go: LAB ONLY, loudly
	var mapper *intake.Mapper
	b.DeadLetters = c.deadLetters() // intakedl.go: nil = off
	if a := c.Intake.Alerts; a != nil {
		if mapper, err = intake.NewMapper(a.MappingConfig); err != nil {
			return nil, err
		}
		d.Scanners = append(d.Scanners, &intake.Alerts{Q: proms[a.Source], Mapper: mapper, Selector: a.Selector, DeadLetters: b.DeadLetters})
		// what each alert means: its rule expression, for the diagnoser (read-only, cached)
		d.Context = append(d.Context, alertrule.New(proms[a.Source]))
	}
	if p := c.workloadRepos(); p != nil { // lab.go
		d.Context = append(d.Context, p)
	}
	var desired func(context.Context, contract.Symptom) ([]map[string]any, error) // the drift check's desired state
	var ksProv *kubestate.Provider
	var upstreamForge workloadspec.Checkouter // fixes_2026_12_14.upstream_facts reads the repository through it
	if c.WorkloadSpec {
		if w.Forge == nil {
			return nil, fmt.Errorf("workload_spec needs a forge (checkout of the gitops repo)")
		}
		f, err := w.Forge(c)
		if err != nil {
			return nil, fmt.Errorf("workload_spec: %w", err)
		}
		upstreamForge = f
		ws := workloadspec.New(f) // after workload_repos: it reads Target.Repo
		// revert_only_cause's "only a condition" case reads the references
		ws.ConfigRefs = c.FixesOf().RevertOnlyCause
		if c.RecentChange != nil {
			ws.BaselineMarkers = c.RecentChange.BaselineMarkers
		}
		d.Context = append(d.Context, ws)
		desired = func(ctx context.Context, s contract.Symptom) ([]map[string]any, error) {
			if s.Target.Repo == "" {
				return nil, nil
			}
			dir, err := f.Checkout(ctx, s.Target.Repo)
			if err != nil {
				return nil, err
			}
			defer os.RemoveAll(dir)
			return gitops.RenderAll(dir, s.Target.Namespace, s.Target.Name)
		}
	}
	var fm *factorymanifest.Provider
	if len(c.Manifests) > 0 {
		fm = factorymanifest.New(c.Manifests...)
		d.Context = append(d.Context, fm)
	}
	if x := c.ExternalActors; x != nil {
		d.Context = append(d.Context, &externalactors.Provider{Kinds: x.Kinds, F: kubeobj.Kubectl{Bin: x.Kubectl, Kubeconfig: c.Path(x.Kubeconfig), Context: x.Context, Timeout: time.Duration(x.Timeout)}})
	}
	var rcProv *recentchange.Provider // dep_localization reads the suspect's change through it
	if rc := c.RecentChange; rc != nil {
		rcp := recentchange.New(proms[rc.Source], time.Duration(rc.Lookback))
		rcp.MinHealthy = time.Duration(rc.MinHealthy)
		rcp.SyncWindow = time.Duration(rc.SyncWindow)
		rcp.ConfigRefs = c.FixesOf().RevertOnlyCause
		rcp.TemplateRollout = c.FixesOf().Origin
		rcp.RevivedReplicaSets = rc.RevivedReplicaSets
		d.Context = append(d.Context, rcp)
		rcProv = rcp
		if upstreamForge != nil { // after the target's own recent change: it appends to that document
			d.Context = append(d.Context, &upstream.Provider{Forge: upstreamForge, Changes: rcp})
		}
	}
	if sg := c.Signals; sg != nil {
		d.Context = append(d.Context, &signals.Provider{Src: proms[sg.Source], Requests: sg.Requests, Window: time.Duration(sg.Window),
			Baseline: time.Duration(sg.Baseline), Gap: time.Duration(sg.Gap), ProbeWindow: time.Duration(sg.ProbeWindow)})
	}
	if db := c.DBState; db != nil {
		d.Context = append(d.Context, &dbstate.Provider{Src: proms[db.Source], Selector: db.Selector,
			Baseline: time.Duration(db.Baseline), Window: time.Duration(db.Window), SeqLow: db.SeqLow})
	}
	if ac := c.Activity; ac != nil {
		var pairs []activity.IntakePair
		for _, ip := range ac.Intake {
			pairs = append(pairs, activity.IntakePair{Inflow: ip.Inflow, Outflow: ip.Outflow, Select: ip.Select})
		}
		d.Context = append(d.Context, &activity.Provider{Src: proms[ac.Source], Errors: ac.Errors, Throughput: ac.Throughput, Lag: ac.Lag,
			Exclude: ac.Exclude, Baseline: time.Duration(ac.Baseline), Gap: time.Duration(ac.Gap), MaxMetrics: ac.MaxMetrics, Intake: pairs})
	}
	if sb := c.Siblings; sb != nil {
		d.Context = append(d.Context, &siblings.Provider{Src: proms[sb.Source], Errors: sb.Errors, Throughput: sb.Throughput, Exclude: sb.Exclude,
			Window: time.Duration(sb.Window), Baseline: time.Duration(sb.Baseline), Gap: time.Duration(sb.Gap), MaxMetrics: sb.MaxMetrics})
	}
	if ks := c.KubeState; ks != nil {
		ksProv = &kubestate.Provider{Lookback: time.Duration(ks.Lookback), Desired: desired,
			Appliers: ks.Appliers, IgnoreManagers: ks.IgnoreManagers,
			WithoutBlocked: slices.Contains(ks.Without, "blocked"), WithoutStrays: slices.Contains(ks.Without, "strays"),
			EnvValueDrift:  c.PolicyTier().Diff().EnvValueDrift, // lab tier only (tier.go)
			StrayOverDrift: c.driftParts(), DriftMemory: c.driftParts(),
			ClusterWide: c.clusterWideReads(), // policycfg.go: by data class
			Get:         kubestate.Kubectl{Bin: ks.Kubectl, Kubeconfig: c.Path(ks.Kubeconfig), Context: ks.Context, Timeout: time.Duration(ks.Timeout)}}
		d.Context = append(d.Context, ksProv)
		if p := c.depLocProvider(upstreamForge, ksProv.Get, proms, rcProv); p != nil { // deploc.go
			d.Context = append(d.Context, p)
		}
	}
	if c.Logs != nil {
		d.Context = append(d.Context, &kubelogs.Provider{R: c.logsReader(), Lines: c.Logs.Lines})
	}
	if ts := c.tracesSource(); ts != nil { // design §6.21
		d.Context = append(d.Context, &traces.Provider{S: ts})
	}
	if r := c.Intake.Review; r != nil {
		if fm == nil {
			return nil, fmt.Errorf("intake.review needs manifests")
		}
		d.Scanners = append(d.Scanners, &intake.Review{APIs: fm, Every: time.Duration(r.Every)})
	}
	d.Context = tr.Contexts(d.Context) // trace.go
	reportOnly := c.ReportOnly()
	if w.Store == nil || (!reportOnly && (w.Forge == nil || w.Proposer == nil)) {
		return nil, fmt.Errorf("store / forge / proposer are not wired in this build (cmd/remedy wiring)")
	}
	if w.Ledger != nil { // before the diagnoser: the accuracy gate reads it
		if d.Ledger, err = w.Ledger(c); err != nil {
			return nil, fmt.Errorf("ledger: %w", err)
		}
	}

	var aiFB *AIFallback
	if w.Diagnoser != nil {
		d.Diagnoser, err = w.Diagnoser(c, srcs)
	} else {
		var eng *diagnose.Engine
		if eng, err = ruleEngine(c, srcs); err == nil && c.AI != nil {
			var closeModel func() error
			if aiFB, closeModel, err = c.BuildAI(); err == nil {
				b.closers = append(b.closers, closeModel)
				eng.Fallback = aiFB
				d.Reviser = aiFB
				if d.Ledger != nil {
					acc := c.accuracy(d.Ledger)
					eng.Gate = c.gate(c.coldStartGate(traceGate(tr, acc), acc.VerdictModel), log) // lab.go: lab_bypass; coldstart.go; trace.go
				} // no ledger: the engine makes every AI conclusion report-only
			}
		}
		if err == nil {
			d.Diagnoser = c.gateTierDiagnoser(c.traceDiagnoser(tr, eng, aiFB)) // trace.go: eng itself when off; coldstart.go
			d.Diagnoser = c.liveDiagnoser(d.Diagnoser, aiFB, srcs)             // liveops.go: itself when off
		}
	}
	d.Trace = tr
	if b.Parked = c.deadLetterPolicy(); b.Parked != nil { // intakedl.go: nil = off (an interface holding a nil pointer would not be)
		d.DeadLetters = b.Parked
	}
	if err != nil {
		return fail(fmt.Errorf("diagnoser: %w", err))
	}
	if d.Store, err = w.Store(c); err != nil {
		return fail(fmt.Errorf("store: %w", err))
	}
	b.Store = d.Store
	d.Ledger = c.gateLedger(d.Ledger, d.Store) // coldstart.go: d.Ledger itself unless gate.cold_start / lab_bypass
	if aiFB != nil {                           // the day's AI usage across processes: this store + the ledger (usage.go)
		aiFB.Usage = &Usage{Store: d.Store, Ledger: d.Ledger}
	}
	b.closers = append(b.closers, d.Store.Close)

	opts := Options{Interval: time.Duration(c.Interval), ReportOnly: reportOnly, PolicyTier: c.PolicyTier(), Allow: c.AllowPolicy(), Repeat: c.repeatLimit(), Ops: c.policyOps(), Workers: c.Diagnosis.Workers, Cascade: c.Cascade.options(),
		Rescan: time.Duration(c.Diagnosis.Rescan), PassMax: time.Duration(c.Diagnosis.PassMax), Timeouts: c.timeouts(),
		LedgerCases: c.Ledger.Cases, DataClass: c.dataClass()}
	if a := c.Intake.Alerts; a != nil {
		opts.Settle = time.Duration(a.Settle)
	}
	if in, ok := c.intensity(); ok { // restartcfg.go: the process's restart intensity (supervise)
		supervise.SetIntensity(in)
	}
	if reportOnly {
		rep := &MarkdownReporter{Dir: c.Path(c.Reports)}
		if aiFB != nil {
			rep.Runs = aiFB
		}
		d.Reporter = rep
	} else {
		if d.Forge, err = w.Forge(c); err != nil {
			return fail(fmt.Errorf("forge: %w", err))
		}
		if c.Reports != "" {
			d.Reporter = &MarkdownReporter{Dir: c.Path(c.Reports)}
		}
		if d.Proposer, err = w.Proposer(c, d.Store, d.Forge, srcs); err != nil {
			return fail(fmt.Errorf("proposer: %w", err))
		}
		if d.Proposer, d.Forge, err = c.wireLive(d.Proposer, d.Forge, aiFB, srcs); err != nil { // liveops.go: themselves when off
			return fail(err)
		}
		d.Proposer = traceProposer(tr, d.Proposer) // trace.go
		var hold verify.HoldState = verify.NewMemHold()
		hp := c.Verify.HoldState
		if hp == "" && c.State != "" {
			hp = filepath.Join(c.State, "verify-hold.json")
		}
		if hp != "" {
			if hold, err = verify.OpenFileHold(c.Path(hp)); err != nil {
				return fail(fmt.Errorf("verify hold state: %w", err))
			}
		}
		d.Verifier = &verify.Verifier{Sources: srcs, Hold: hold, HoldOverride: time.Duration(c.Verify.Hold), WithinOverride: time.Duration(c.Verify.Within),
			Trigger: c.Verify.Trigger, Discriminating: c.Verify.Discriminating, Cure: c.Verify.Cure, Timeouts: c.timeouts()}
		if c.Verify.RegressionOn() {
			d.Verifier.Regression = c.Verify.regressionWatch()
		}
		if rr := c.Verify.RevertReview; rr != nil { // revertreview.go
			if !c.Verify.RegressionOn() {
				return fail(fmt.Errorf("verify.revert_review needs the regression watch (verify.regression_watch or verify.trigger)"))
			}
			d.RevertReview = &RevertReview{Settle: time.Duration(rr.Settle)}
		}
		if ksProv != nil && ksProv.Desired != nil { // a resync that had to remove fields: are they gone? (design §6.16)
			d.Verifier.Remaining = remainingFields(ksProv)
			if c.driftParts() { // a resync whose object no longer differs: its cause is gone (fixparts.go)
				d.Verifier.ResyncCause, d.Verifier.Drifted = true, driftedFields(ksProv)
			}
		}
		if c.Verify.RevertCause { // a revert-change whose culprit's change is gone from the live object (revertcause.go)
			if ksProv == nil || upstreamForge == nil {
				return fail(fmt.Errorf("verify.revert_cause needs kube_state and workload_spec (the live object and the repository)"))
			}
			d.Verifier.RevertCause, d.Verifier.Reverted = true, revertedFields(upstreamForge, ksProv.Get)
		}
		if c.Verify.HealthOn() {
			d.Verifier.Health = &verifycheck.Health{Window: time.Duration(c.Verify.HealthWindow)}
		}
		opts.LiveAfter, opts.LiveManual, _ = c.Live()
	}
	if g := c.Regression; g != nil {
		rc := &regress.Capturer{Dir: c.Path(g.Dir), DataClass: c.regressionDataClass(), Instance: g.Instance}
		if (g.Gitops == nil || *g.Gitops) && w.Forge != nil {
			if rc.Forge, err = w.Forge(c); err != nil {
				return fail(fmt.Errorf("regression: %w", err))
			}
		}
		d.Regress = rc
	}
	if h := c.HorizontalScan; h != nil && !reportOnly { // report-only never verifies a fix: nothing triggers a scan
		sc := &scan.Scanner{Forge: d.Forge, Scope: h.Scope, NearLimit: h.NearLimit, Throttled: h.Throttled, Window: time.Duration(h.Window)}
		if h.Source != "" {
			sc.Source = srcs[h.Source]
		}
		if h.MemoryFloor != "" {
			sc.MemoryFloor, _ = gitops.MemBytes(h.MemoryFloor)
		}
		rd := h.Reports
		if rd == "" {
			rd = filepath.Join(c.State, "scan")
		}
		d.Horizontal = &Horizontal{Scanner: sc, Reports: c.Path(rd), OpenPRs: h.OpenPRs}
	}
	if c.ObsGap != nil {
		var f port.Forge
		if c.ObsGap.Definitions.Repo != "" {
			if f = d.Forge; f == nil && w.Forge != nil {
				if f, err = w.Forge(c); err != nil {
					return fail(fmt.Errorf("observability_gap: %w", err))
				}
			}
		}
		if d.ObsGap, err = c.BuildObsGap(proms, f); err != nil {
			return fail(err)
		}
	}
	if p := c.batchingPolicy(opts); p != nil && d.Admission == nil { // storm.go: nil = off
		d.Admission, b.Storm = p, p.Storm
	}
	s, err := New(d, opts)
	if err != nil {
		return fail(err)
	}
	b.Server = s
	if mapper != nil {
		b.Webhook = &intake.Webhook{Mapper: mapper, Sink: s.Accept, Log: log, DeadLetters: b.DeadLetters}
		if b.Storm != nil {
			b.Webhook.Sink = s.AcceptMerged(b.Storm) // storm.go: repeated deliveries merged in the inbox
		}
	}
	return b, nil
}

// RuleEngine: the default diagnoser — the rule engine over the configured rule directories.
func RuleEngine(c *Config, srcs port.Sources) (port.Diagnoser, error) {
	return ruleEngine(c, srcs)
}

// ruleEngine: the rule engine; with an AI configured, no rule directory is needed (every symptom then
// goes to the AI).
func ruleEngine(c *Config, srcs port.Sources) (*diagnose.Engine, error) {
	if len(c.Rules) == 0 && c.AI == nil {
		return nil, fmt.Errorf("no rule directories (rules:)")
	}
	var all []*rule.Compiled
	for _, dir := range c.Rules {
		set, err := rule.LoadDir(dir)
		if err != nil {
			return nil, err
		}
		all = append(all, set.Rules...)
	}
	set, err := rule.NewSet(all)
	if err != nil {
		return nil, err
	}
	return &diagnose.Engine{Rules: set, Sources: srcs, PolicyTier: c.PolicyTier(), Allow: c.AllowPolicy(), Vocab: c.VocabOf(), Fixes: c.FixesOf(),
		Stages: c.diagnoseStages(), Pipeline: c.diagnosePipeline(), Arbitration: c.arbitration(), Timeouts: c.timeouts()}, nil
}

// driftedFields: verify.Verifier.Drifted over kube_state — what the resynced object (the proposal's kind / name) still
// differs in from the repository.
func driftedFields(p *kubestate.Provider) func(context.Context, port.Incident) ([]string, error) {
	return func(ctx context.Context, inc port.Incident) ([]string, error) {
		kind, _ := inc.Proposal.Change.Fields["kind"].(string)
		name, _ := inc.Proposal.Change.Fields["name"].(string)
		return p.DriftOf(ctx, inc.Symptom, kind, name)
	}
}

// remainingFields: verify.Verifier.Remaining over kube_state — the fields of the resynced object still live and
// undeclared, among those the resync had to remove.
func remainingFields(p *kubestate.Provider) func(context.Context, port.Incident, []string) ([]string, error) {
	return func(ctx context.Context, inc port.Incident, fields []string) ([]string, error) {
		kind, _ := inc.Proposal.Change.Fields["kind"].(string)
		name, _ := inc.Proposal.Change.Fields["name"].(string)
		live, err := p.Undeclared(ctx, inc.Symptom, kind, name)
		if err != nil {
			return nil, err
		}
		set := map[string]bool{}
		for _, f := range live {
			set[f] = true
		}
		var still []string
		for _, f := range fields {
			if set[f] {
				still = append(still, f)
			}
		}
		return still, nil
	}
}

// CascadeConfig: remedy.yaml `cascade:`.
type CascadeConfig struct {
	Hold        *bool    `yaml:"hold,omitempty"`      // default true
	Correlate   *bool    `yaml:"correlate,omitempty"` // default true: same-workload SLO alerts share one diagnosis
	Window      Duration `yaml:"window,omitempty"`
	HoldTimeout Duration `yaml:"hold_timeout,omitempty"`
}

// DiagnosisConfig: remedy.yaml `diagnosis:`.
type DiagnosisConfig struct {
	// Workers: diagnoses run at the same time (default 1: one after the other).
	Workers int `yaml:"workers,omitempty"`
	// Rescan: while diagnoses run (and between passes of serve), re-scan the alerts this often (default 20s).
	Rescan Duration `yaml:"rescan,omitempty"`
	// PassMax: one pass diagnoses for at most this long (default 30m; a hard bound, also for `remedy once`): running
	// diagnoses are cancelled then and retried on the next pass.
	PassMax Duration `yaml:"pass_max,omitempty"`
}

const (
	defaultCascadeWindow = 15 * time.Minute
	defaultHoldTimeout   = 10 * time.Minute
)

// options: the loop's cascade options from the config (hold on by default).
func (c CascadeConfig) options() Cascade {
	o := Cascade{Hold: c.Hold == nil || *c.Hold, Correlate: c.Correlate == nil || *c.Correlate, Window: time.Duration(c.Window), HoldTimeout: time.Duration(c.HoldTimeout)}
	if o.Window <= 0 {
		o.Window = defaultCascadeWindow
	}
	if o.HoldTimeout <= 0 {
		o.HoldTimeout = defaultHoldTimeout
	}
	return o
}

func (c *Config) checkCascade() error {
	if c.Diagnosis.Workers < 0 || c.Diagnosis.Workers > 16 {
		return fmt.Errorf("diagnosis.workers: %d (1–16)", c.Diagnosis.Workers)
	}
	if c.Diagnosis.Rescan < 0 || c.Diagnosis.PassMax < 0 || (c.Diagnosis.Rescan > 0 && time.Duration(c.Diagnosis.Rescan) < time.Second) {
		return fmt.Errorf("diagnosis.rescan / pass_max: must not be negative; rescan at least 1s")
	}
	if c.Cascade.Window < 0 || c.Cascade.HoldTimeout < 0 {
		return fmt.Errorf("cascade: window / hold_timeout must not be negative")
	}
	return nil
}

// SuperviseConfig: remedy.yaml supervise — per-kind bounds of the supervised plugin calls (context, source, stage, ai,
// gate, verify, scan). A kind not named has its default (supervise.Defaults); 0 = no bound of its own.
//
//	supervise: {timeouts: {stage: 30s, ai: 20m}}
type SuperviseConfig struct {
	Timeouts map[string]Duration `yaml:"timeouts,omitempty"`
}

func (c *Config) checkSupervise() error {
	if c.Supervise == nil {
		return nil
	}
	for k, d := range c.Supervise.Timeouts {
		known := false
		for _, kind := range supervise.Kinds {
			known = known || string(kind) == k
		}
		if !known || d < 0 {
			return fmt.Errorf("supervise.timeouts: %q: a kind of %v with a duration not negative", k, supervise.Kinds)
		}
	}
	return nil
}

// timeouts: the configured bounds (nil = the defaults).
func (c *Config) timeouts() supervise.Timeouts {
	if c.Supervise == nil || len(c.Supervise.Timeouts) == 0 {
		return nil
	}
	t := supervise.Timeouts{}
	for k, d := range c.Supervise.Timeouts {
		t[supervise.Kind(k)] = time.Duration(d)
	}
	return t
}
