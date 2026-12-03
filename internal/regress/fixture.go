// Package regress: incidents → regression fixtures (design §6.10). A replay fixture (zoo-replay/v1, the format
// the zoo's replay harness reads) holds what the post-alert pipeline needs to run again without the system: the
// symptom as the platform had it after the context providers, the moment it was diagnosed, the query results the
// diagnosis kept, the target's gitops tree. A regression fixture adds the expected answer and where that answer
// came from:
//
//	zoo-scenario        the fault zoo's scenario (the injected fault is known)
//	human               a person labeled the incident (ledger human label, or `remedy regress label`)
//	verified-resolved   the platform's fix was merged and the effect check confirmed it (root track, no
//	                    mitigation before it): the category and the op that worked
//
// Never the model's own diagnosis: an incident without one of these is captured as pending-label and is not
// scored until someone labels it. Fixtures are redacted before they are written and refused if anything secret-
// looking is left (Check); they hold synthetic (zoo) or personal-cluster data only (DataClass) — never company
// data.
package regress

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Schema: the replay fixture format (e2e/zoo/runner reads it).
const Schema = "zoo-replay/v1"

// Label statuses and sources.
const (
	StatusLabeled = "labeled"
	StatusPending = "pending-label"

	SourceZoo      = "zoo-scenario"
	SourceHuman    = "human"
	SourceVerified = "verified-resolved"
)

// Data classes a fixture may hold. Company data never goes into a fixture.
const (
	DataSynthetic = "synthetic" // the fault zoo, test beds
	DataPersonal  = "personal"  // the operator's own clusters (home lab / personal)
)

// Fixture: one replayable case (zoo-replay/v1). Per-run zoo fixtures leave the regression fields empty (their
// expectation is the scenario catalog's); regression fixtures carry ID, Expect and Label.
type Fixture struct {
	Schema     string            `json:"schema"`
	Scenario   string            `json:"scenario,omitempty"`
	SourceRun  string            `json:"source_run,omitempty"`
	Remedy     string            `json:"remedy,omitempty"`
	Storefront string            `json:"storefront,omitempty"`
	Made       time.Time         `json:"made"`
	TSDB       string            `json:"tsdb,omitempty"`
	Gitops     map[string]string `json:"gitops"`
	Rendered   map[string]string `json:"rendered,omitempty"`
	Incidents  []Incident        `json:"incidents"`

	// regression fixtures
	ID        string  `json:"id,omitempty"`
	Expect    *Expect `json:"expect,omitempty"`
	Label     *Label  `json:"label,omitempty"`
	Origin    string  `json:"origin,omitempty"`     // what it was captured from (Chinese / free text)
	DataClass string  `json:"data_class,omitempty"` // synthetic | personal
	Instance  string  `json:"instance,omitempty"`   // the platform instance that captured it
}

// Incident: one incident of the case.
type Incident struct {
	ID       string                       `json:"id"`
	Symptom  contract.Symptom             `json:"symptom"`
	EvalAt   time.Time                    `json:"eval_at"`
	Recorded map[string]contract.Recorded `json:"recorded,omitempty"`
	Live     *Live                        `json:"live,omitempty"`
}

// Live: what the live run / instance made of the incident (for comparison only, never the expectation).
type Live struct {
	State      string `json:"state"`
	By         string `json:"by,omitempty"`
	Category   string `json:"category,omitempty"`
	Layer      string `json:"layer,omitempty"`
	Fix        string `json:"fix,omitempty"`
	Mitigation string `json:"mitigation,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// Expect: the expected answer. Empty Fix / Outcome = not checked (a label that only knows the category).
type Expect struct {
	Category string   `json:"category"`
	Accept   []string `json:"accept,omitempty"`   // also right (default: category only)
	Workload string   `json:"workload,omitempty"` // the incident target the answer is about
	Fix      string   `json:"fix,omitempty"`      // none | rollback | manual | <plugin>/<op>
	Outcome  string   `json:"outcome,omitempty"`  // resolved | mitigated | report-only | no-fix
	Note     string   `json:"note,omitempty"`
}

// Label: where the expectation came from.
type Label struct {
	Status   string    `json:"status"`             // labeled | pending-label
	Source   string    `json:"source,omitempty"`   // zoo-scenario | human | verified-resolved
	Scenario string    `json:"scenario,omitempty"` // zoo-scenario: the scenario id (its current expectation wins at replay)
	By       string    `json:"by,omitempty"`
	At       time.Time `json:"at"`
	Note     string    `json:"note,omitempty"`
	// Checks: verified-resolved — the checks that held (contract.Outcome.Verified). Labels written before the checks
	// were recorded have none: they may rest on the symptom alone and need a re-check (NeedsRecheck).
	Checks []string `json:"checks,omitempty"`
}

// NeedsRecheck: a verified-resolved label that rests on symptom clearance alone (or predates recording the checks):
// not scored until a person labels it (remedy regress label) — a wrong fix that cleared a secondary alert would
// otherwise be baked in as the answer.
func (f Fixture) NeedsRecheck() bool {
	return f.Label != nil && f.Label.Status == StatusLabeled && f.Label.Source == SourceVerified && !BeyondSymptom(f.Label.Checks)
}

// Key: the fixture's id in results (ID, else the scenario).
func (f Fixture) Key() string {
	if f.ID != "" {
		return f.ID
	}
	return f.Scenario
}

// Regression: a regression fixture (it carries its own expectation or awaits one).
func (f Fixture) Regression() bool { return f.ID != "" }

// Scored: replays of it are scored (per-run fixtures, labeled regression fixtures).
func (f Fixture) Scored() bool {
	if !f.Regression() {
		return true
	}
	return f.Label != nil && f.Label.Status == StatusLabeled && f.Expect != nil && f.Expect.Category != "" && !f.NeedsRecheck()
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,120}$`)

// Validate: a regression fixture is complete and consistent.
func (f Fixture) Validate() error {
	if f.Schema != Schema {
		return fmt.Errorf("schema %q", f.Schema)
	}
	if !idRe.MatchString(f.ID) {
		return fmt.Errorf("id %q (lower-case letters, digits, . _ -)", f.ID)
	}
	if f.DataClass != DataSynthetic && f.DataClass != DataPersonal {
		return fmt.Errorf("%s: data_class %q (synthetic | personal; company data never goes into a fixture)", f.ID, f.DataClass)
	}
	if len(f.Incidents) == 0 {
		return fmt.Errorf("%s: no incidents", f.ID)
	}
	if f.Label == nil {
		return fmt.Errorf("%s: no label (pending-label when nobody has labeled it)", f.ID)
	}
	switch f.Label.Status {
	case StatusPending:
	case StatusLabeled:
		switch f.Label.Source {
		case SourceZoo, SourceHuman, SourceVerified:
		default:
			return fmt.Errorf("%s: label source %q (zoo-scenario | human | verified-resolved)", f.ID, f.Label.Source)
		}
		if f.Expect == nil || f.Expect.Category == "" {
			return fmt.Errorf("%s: labeled without an expected category", f.ID)
		}
		if f.Label.Source == SourceZoo && (f.Label.Scenario == "" || f.DataClass != DataSynthetic) {
			return fmt.Errorf("%s: zoo-scenario label needs the scenario and data_class synthetic", f.ID)
		}
	default:
		return fmt.Errorf("%s: label status %q", f.ID, f.Label.Status)
	}
	if found := Check(f); len(found) > 0 {
		return fmt.Errorf("%s: secret-looking content: %s", f.ID, strings.Join(found, "; "))
	}
	return nil
}

// Write redacts f, validates it and writes <dir>/<id>.json. Nothing is written when it does not validate.
func Write(dir string, f Fixture) (string, error) {
	Redact(&f)
	if err := f.Validate(); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, f.ID+".json")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return "", err
	}
	return p, os.Rename(tmp, p)
}

// Read one fixture file.
func Read(p string) (Fixture, error) {
	var f Fixture
	b, err := os.ReadFile(p)
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("%s: %w", p, err)
	}
	return f, nil
}

// Load: every fixture (*.json, schema zoo-replay/v1) of a directory, sorted by file name.
func Load(dir string) ([]Fixture, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var out []Fixture
	for _, p := range files {
		f, err := Read(p)
		if err != nil {
			return nil, err
		}
		if f.Schema == Schema {
			out = append(out, f)
		}
	}
	return out, nil
}

// RecordedOf: the query results a diagnosis kept (its claims' evidence).
func RecordedOf(d *contract.Diagnosis) map[string]contract.Recorded {
	if d == nil {
		return nil
	}
	out := map[string]contract.Recorded{}
	for _, h := range d.Hypotheses {
		for _, c := range h.Claims {
			e := c.Evidence
			if e.Query == "" || (e.Value == nil && e.Text == "") {
				continue
			}
			out[e.Query] = contract.Recorded{Source: e.Source, Query: e.Query, Value: e.Value, Text: e.Text}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Truncate to n runes.
func Truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
