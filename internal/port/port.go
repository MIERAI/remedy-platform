// Package port: the interfaces between remedy-platform's packages. Each implementation lives in its
// own package and is owned by one workstream; changing a signature here is a cross-team change.
package port

import (
	"context"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Query: a read-only question to a source plugin.
type Query struct {
	Source string    // source name (registry key)
	Expr   string    // already templated
	At     time.Time // evaluation time; zero = now
	Name   string    // evidence name, when the query comes from a rule (offline case sources key on it)
}

// Result: the answer. Numeric results set Value (for vectors: the max over series, Series = count).
type Result struct {
	Value  *float64
	Text   string
	Series int
}

// Source: read-only access to observations (Prometheus, a recorded case, an incident bundle ...).
// Implementations must never write to the observed system.
type Source interface {
	Name() string
	Query(ctx context.Context, q Query) (Result, error)
}

// Sources: a registry by name.
type Sources interface {
	Get(name string) (Source, bool)
}

// Diagnoser: symptom → diagnosis. Rule engine and AI both implement it; the orchestrator chains them.
type Diagnoser interface {
	Diagnose(ctx context.Context, s contract.Symptom) (contract.Diagnosis, error)
}

// ContextProvider: enriches a symptom's target (e.g. factory manifest: which design file an API lives in,
// whether the workload serves factory APIs; deploy history).
type ContextProvider interface {
	Enrich(ctx context.Context, s *contract.Symptom) error
}

// PR: a change request on a forge.
type PR struct {
	ID       string // forge-specific (number for GitHub, branch for local)
	URL      string
	Repo     string
	Branch   string
	State    string // open | merged | closed
	MergedAt *time.Time
	ClosedAt *time.Time
	Reason   string // closing comment / rejection reason when available
}

// Forge: where PRs live. Implementations: localgit (tests, M1), github (gh CLI).
type Forge interface {
	// Open creates branch from the repo's default branch with the given working-tree edits already applied
	// by the caller in workdir (see Workspace), commits, and opens a PR.
	Open(ctx context.Context, repo, branch, title, body string, workdir string) (PR, error)
	Get(ctx context.Context, repo, id string) (PR, error)
	FindByBranch(ctx context.Context, repo, branch string) (*PR, error)
	Comment(ctx context.Context, repo, id, body string) error
	// Checkout gives a fresh working copy of repo's default branch in a temp dir (caller removes it).
	Checkout(ctx context.Context, repo string) (workdir string, err error)
}

// Fixer: lands a FixSpec in a working copy. Implemented by the plugin client (internal/fixer) that
// speaks plugin/v1 to an external executable.
type Fixer interface {
	Capabilities(ctx context.Context, plugin string) ([]string, error)
	Apply(ctx context.Context, plugin string, workdir string, target contract.Target, change contract.FixSpec) (contract.PluginResponse, error)
}

// Incident: the platform's unit of work (design §6.4).
type Incident struct {
	ID            string
	Symptom       contract.Symptom
	State         string // open | diagnosing | diagnosed | proposed | pr-open | merged | verifying | resolved | not-effective | rejected | report-only | no-fix
	Diagnosis     *contract.Diagnosis
	Proposal      *contract.Proposal
	PR            *PR
	LiveAt        *time.Time // when the fix went live (merged + deployed); verify deadline counts from here
	Outcome       *contract.Outcome
	PreviousFixes []string
	Tried         []contract.PreviousFix // details of PreviousFixes: what was changed and what was observed
	Cost          *contract.Cost         // every model call made for the incident (diagnoses, escalations, revisions)
	// PolicyTier: the action policy tier the incident was handled under (decide.Tier: default | lab), written by the
	// server on every store write when it is empty. Scoring picks the expected-action columns by it; a record
	// without it was written before tiers existed.
	PolicyTier string `json:"policy_tier,omitempty"`
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Store: in-flight state (SQLite). Experience (outcomes, cases) goes to the ledger (git), not here.
type Store interface {
	PutIncident(ctx context.Context, inc Incident) error
	GetIncident(ctx context.Context, id string) (*Incident, error)
	FindOpenByFingerprint(ctx context.Context, fingerprint string) (*Incident, error)
	ListByState(ctx context.Context, states ...string) ([]Incident, error)
	// Rejection memory (design §6.2): proposal id → reason + the evidence values at rejection time.
	PutRejection(ctx context.Context, proposalID, reason string, evidence []contract.Evidence, at time.Time) error
	GetRejection(ctx context.Context, proposalID string) (reason string, evidence []contract.Evidence, at time.Time, found bool, err error)
	// Rate limit: count of PRs opened for a target repo since t.
	CountPRsSince(ctx context.Context, repo string, since time.Time) (int, error)
	Close() error
}

// Ledger: the experience library (private git data repo, design §7.2). Writes go through a PR.
type Ledger interface {
	RecordOutcome(ctx context.Context, o contract.Outcome, c *contract.Case) (PR, error)
	// Outcomes for accuracy accounting (design §5): most recent first.
	Outcomes(ctx context.Context, category string, by string, limit int) ([]contract.Outcome, error)
}

// Model: a language model behind a command (same idea as api-factory's factory.yaml: command + args,
// model id pinned). Complete returns the raw text output.
type Model interface {
	ID() string
	Complete(ctx context.Context, prompt string) (string, error)
}
