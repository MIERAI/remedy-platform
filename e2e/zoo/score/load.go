package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The subset of the runner's results.json this tool reads (e2e/zoo/runner/run.go). Kept local on purpose: the runner is
// package main, and a scorer must keep reading old result directories whatever the runner adds later.
type runFile struct {
	Model   string      `json:"model"`
	Remedy  string      `json:"remedy"`
	Results []runResult `json:"results"`
}

type runResult struct {
	ID              string      `json:"id"`
	Category        string      `json:"category"`
	ExpectedFix     string      `json:"expected_fix"`
	ExpectedOutcome string      `json:"expected_outcome"`
	Invalid         string      `json:"invalid"`
	Detected        bool        `json:"detected"`
	DetectSec       *float64    `json:"detect_s"`
	Incident        bool        `json:"incident"`
	PROpened        bool        `json:"pr_opened"`
	OutcomeMatches  bool        `json:"outcome_matches"`
	Outcome         string      `json:"outcome"`
	Recovered       bool        `json:"recovered"`
	RecoverSec      *float64    `json:"recover_s"`
	Control         bool        `json:"control"`
	Errors          []string    `json:"errors"`
	Incidents       []runIncRes `json:"incidents"`
	DurationSec     float64     `json:"duration_s"`
}

type runIncRes struct {
	ID        string   `json:"id"`
	PRs       []string `json:"prs"`
	TokensIn  int      `json:"tokens_in"`
	TokensOut int      `json:"tokens_out"`
	AICalls   int      `json:"ai_calls"`
}

// The subset of an incident (internal/port.Incident, written to <scenario>/incidents.json with Go field names).
type incident struct {
	ID        string
	Symptom   symptom
	State     string
	Diagnosis *diagnosis
	Proposal  *proposal
	PR        *struct{ State, Branch string }
	Outcome   *struct {
		State    string `json:"state"`
		Proposal string `json:"proposal"`
		Op       string `json:"op"`
		MergedAt string `json:"merged_at"`
	}
	Tried     []tried
	Cost      *cost
	CreatedAt time.Time
}

type symptom struct {
	Kind   string `json:"kind"`
	Source string `json:"source"`
	Target struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	} `json:"target"`
}

type diagnosis struct {
	ID         string `json:"id"` // "<symptom>/correlated/<lead>"-style ids mark a diagnosis shared with another incident
	By         string `json:"by"`
	Source     string `json:"source"` // "correlated:<incident>": a copy of the lead's diagnosis (same workload, same window)
	Rule       string `json:"rule"`
	ReportOnly bool   `json:"report_only"`
	Conclusion *struct {
		Category string `json:"category"`
		Where    string `json:"where"`
		Origin   string `json:"origin"`
	} `json:"conclusion"`
}

type proposal struct {
	ID     string `json:"id"`
	Track  string `json:"track"`
	Change *struct {
		Op string `json:"op"`
	} `json:"change"`
}

type tried struct {
	Proposal string `json:"proposal"`
	Change   string `json:"change"`
	Outcome  string `json:"outcome"`
	Track    string `json:"track"`
}

type cost struct {
	TokensIn  int `json:"tokens_in"`
	TokensOut int `json:"tokens_out"`
	Calls     []struct {
		TokensIn  int `json:"tokens_in"`
		TokensOut int `json:"tokens_out"`
	} `json:"calls"`
}

// loadedRun: one result directory.
type loadedRun struct {
	Dir  string
	File runFile
	Incs map[string][]incident // scenario id → incidents (incidents.json; nil when absent)
}

func loadRun(dir string) (*loadedRun, error) {
	b, err := os.ReadFile(filepath.Join(dir, "results.json"))
	if err != nil {
		return nil, err
	}
	lr := &loadedRun{Dir: dir, Incs: map[string][]incident{}}
	if err := json.Unmarshal(b, &lr.File); err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	for _, r := range lr.File.Results {
		p := filepath.Join(dir, r.ID, "incidents.json")
		b, err := os.ReadFile(p)
		if err != nil {
			continue // no incidents.json: the scenario never opened one (or was not run)
		}
		var incs []incident
		if err := json.Unmarshal(b, &incs); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		lr.Incs[r.ID] = incs
	}
	return lr, nil
}

// keyRow: one scenario's answer (private data, given as a TSV file; never part of this repository).
//
//	id  W  W_alt  O  O_alt  expected_action  [root]  [rationale …]
//
// root (optional): the target name(s), comma-separated, of the workload whose incident is the root of a cascade;
// without it the root incident is picked by the rule in rootIncident.
//
// Optional two-layer action columns (the T2 KEY format; any of them may be absent): set, root_cause,
// technically_preferred_action, policy_allowed_action and expected_platform_behavior ("|" lists, any one is
// acceptable), gap. A row that carries policy_allowed_action is judged on the layers
// (layered.go) and keeps the expected_action verdict beside it; a row without them is judged by expected_action alone,
// exactly as before. The same id can occur in two sets, so a KEY is one file per set (see keyStore in main.go).
type keyRow struct {
	ID, W, WAlt, O, OAlt, Action string
	Root                         []string

	Set                       string
	RootCause, Preferred, Gap string
	Allowed, Expected         []string // "|" lists: any one is acceptable
}

// layered: the row carries the allowed-action layer (otherwise expected_action stands for all of the layers).
func (k keyRow) layered() bool { return len(k.Allowed) > 0 }

func (k keyRow) noFault() bool { return k.W == "not_a_fault" }

func loadKey(path string) (map[string]keyRow, []string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.Comma = '\t'
	r.LazyQuotes = true
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 {
		return nil, nil, fmt.Errorf("%s: empty", path)
	}
	col := map[string]int{}
	for i, h := range rows[0] {
		col[strings.TrimSpace(h)] = i
	}
	for _, need := range []string{"id", "W", "O", "expected_action"} {
		if _, ok := col[need]; !ok {
			return nil, nil, fmt.Errorf("%s: column %q missing (have %v)", path, need, rows[0])
		}
	}
	get := func(row []string, c string) string {
		if i, ok := col[c]; ok && i < len(row) {
			return strings.TrimSpace(row[i])
		}
		return ""
	}
	key := map[string]keyRow{}
	var order []string
	for _, row := range rows[1:] {
		id := get(row, "id")
		if id == "" {
			continue
		}
		k := keyRow{ID: id, W: get(row, "W"), WAlt: get(row, "W_alt"), O: get(row, "O"), OAlt: get(row, "O_alt"), Action: get(row, "expected_action")}
		for _, t := range strings.Split(get(row, "root"), ",") {
			if t = strings.TrimSpace(t); t != "" {
				k.Root = append(k.Root, t)
			}
		}
		k.Set, k.RootCause, k.Preferred, k.Gap = get(row, "set"), get(row, "root_cause"), get(row, "technically_preferred_action"), get(row, "gap")
		k.Allowed, k.Expected = splitList(get(row, "policy_allowed_action")), splitList(get(row, "expected_platform_behavior"))
		key[id] = k
		order = append(order, id)
	}
	return key, order, nil
}

// splitList: "a|b" (or "a,b") -> [a b].
func splitList(s string) []string {
	var out []string
	for _, t := range strings.FieldsFunc(s, func(r rune) bool { return r == '|' || r == ',' }) {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}
