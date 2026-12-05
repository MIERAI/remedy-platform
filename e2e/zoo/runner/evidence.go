package main

// Evidence expectations (-expect-evidence, with -inputs-only): assertions on what a fixture's first model input holds
// — the evidence package the platform builds (symptom, documents, system prompt) — and on outcomes that need no model
// (rules decide). A change that adds a fact can prove it reaches the model on the fixture it is for, offline, in
// seconds, before any model A/B:
//
//	- fixture: probe-wrong-path            # fixture key (regression fixtures: <scenario>--<origin>)
//	  incident: inc-20261203-15eab0        # optional; empty = any incident of the fixture
//	  block: doc:signals                   # system | symptom | doc:<name> | tried | prompt (the whole prompt)
//	  contains: ["probe failures"]         # every string must occur in the block
//	  matches: ['restarts=[1-9]']          # every regexp must match
//	  absent: ["no data"]                  # none may occur
//	  why: "#44 OTel request rate"         # free text, shown in the report
//	- fixture: cronjob-fail-recover
//	  outcome: {by: rule, category: job_failure, final: report-only}   # the replayed primary incident (no model)
//
// A missing block fails the expectation (the fact did not reach the model). Results: <out>/evidence.json; the
// runner exits non-zero when one fails.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

type EvidenceExpect struct {
	Fixture  string   `yaml:"fixture" json:"fixture"`
	Incident string   `yaml:"incident,omitempty" json:"incident,omitempty"`
	Block    string   `yaml:"block,omitempty" json:"block,omitempty"`
	Contains []string `yaml:"contains,omitempty" json:"contains,omitempty"`
	Matches  []string `yaml:"matches,omitempty" json:"matches,omitempty"`
	Absent   []string `yaml:"absent,omitempty" json:"absent,omitempty"`
	Outcome  *struct {
		By       string `yaml:"by,omitempty" json:"by,omitempty"`
		Category string `yaml:"category,omitempty" json:"category,omitempty"`
		Final    string `yaml:"final,omitempty" json:"final,omitempty"`
	} `yaml:"outcome,omitempty" json:"outcome,omitempty"`
	Why string `yaml:"why,omitempty" json:"why,omitempty"`
}

type EvidenceResult struct {
	EvidenceExpect
	OK       bool     `json:"ok"`
	Failures []string `json:"failures,omitempty"`
	Checked  []string `json:"checked,omitempty"` // incidents looked at
}

func loadExpectations(path string) ([]EvidenceExpect, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var es []EvidenceExpect
	if err := yaml.Unmarshal(b, &es); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for i, e := range es {
		if e.Fixture == "" {
			return nil, fmt.Errorf("%s: expectation %d: fixture is required", path, i+1)
		}
		if e.Outcome == nil && e.Block == "" {
			return nil, fmt.Errorf("%s: expectation %d (%s): block or outcome is required", path, i+1, e.Fixture)
		}
		for _, m := range e.Matches {
			if _, err := regexp.Compile(m); err != nil {
				return nil, fmt.Errorf("%s: expectation %d (%s): %w", path, i+1, e.Fixture, err)
			}
		}
	}
	return es, nil
}

var dataBlockRe = regexp.MustCompile(`(?s)<<<DATA NONCE (\S+)>>>\n(.*?)\n<<<END DATA NONCE (\S+)>>>`)

// inputBlocks: a recorded first call (r1-call-001.txt) split into system / prompt / the delimited data blocks.
func inputBlocks(txt string) map[string]string {
	sys, prompt, _ := strings.Cut(txt, "\n=== prompt ===\n")
	b := map[string]string{"system": strings.TrimPrefix(sys, "=== system ===\n"), "prompt": prompt}
	for _, m := range dataBlockRe.FindAllStringSubmatch(prompt, -1) {
		if m[1] == m[3] {
			b[m[1]] = m[2]
		}
	}
	return b
}

func checkBlock(e EvidenceExpect, blocks map[string]string) []string {
	text, ok := blocks[e.Block]
	if !ok {
		have := make([]string, 0, len(blocks))
		for k := range blocks {
			have = append(have, k)
		}
		sort.Strings(have)
		return []string{fmt.Sprintf("no block %s (have %s)", e.Block, strings.Join(have, ", "))}
	}
	var f []string
	for _, s := range e.Contains {
		if !strings.Contains(text, s) {
			f = append(f, fmt.Sprintf("%s lacks %q", e.Block, s))
		}
	}
	for _, m := range e.Matches {
		if !regexp.MustCompile(m).MatchString(text) {
			f = append(f, fmt.Sprintf("%s does not match /%s/", e.Block, m))
		}
	}
	for _, s := range e.Absent {
		if strings.Contains(text, s) {
			f = append(f, fmt.Sprintf("%s holds %q", e.Block, s))
		}
	}
	return f
}

// checkEvidence: every expectation against <out>/inputs (repeat 1) and the report.
func checkEvidence(out string, rep *ReplayReport, es []EvidenceExpect) []EvidenceResult {
	byID := map[string]ReplayScenario{}
	for _, r := range rep.Results {
		byID[r.ID] = r
	}
	var res []EvidenceResult
	for _, e := range es {
		r := EvidenceResult{EvidenceExpect: e}
		sc, ok := byID[e.Fixture]
		if !ok {
			r.Failures = []string{"fixture not replayed"}
			res = append(res, r)
			continue
		}
		if e.Outcome != nil {
			if len(sc.Runs) == 0 {
				r.Failures = append(r.Failures, "no run")
			} else {
				p, final := sc.Runs[0].Primary, sc.Runs[0].Final
				if e.Outcome.By != "" && p.By != e.Outcome.By {
					r.Failures = append(r.Failures, fmt.Sprintf("by %q, want %q", p.By, e.Outcome.By))
				}
				if e.Outcome.Category != "" && p.Category != e.Outcome.Category {
					r.Failures = append(r.Failures, fmt.Sprintf("category %q, want %q", p.Category, e.Outcome.Category))
				}
				if e.Outcome.Final != "" && final != e.Outcome.Final {
					r.Failures = append(r.Failures, fmt.Sprintf("final %q, want %q", final, e.Outcome.Final))
				}
			}
		}
		if e.Block != "" {
			files, _ := filepath.Glob(filepath.Join(out, "inputs", e.Fixture, "*", "r1-call-001.txt"))
			sort.Strings(files)
			var best []string
			matched := false
			for _, f := range files {
				inc := filepath.Base(filepath.Dir(f))
				if e.Incident != "" && inc != e.Incident {
					continue
				}
				r.Checked = append(r.Checked, inc)
				b, err := os.ReadFile(f)
				if err != nil {
					best = []string{err.Error()}
					continue
				}
				fl := checkBlock(e, inputBlocks(string(b)))
				if len(fl) == 0 {
					matched = true
					break
				}
				if best == nil || len(fl) < len(best) {
					best = fl
				}
			}
			switch {
			case len(r.Checked) == 0:
				r.Failures = append(r.Failures, "no model input recorded for this fixture/incident (rules decided, or not replayed)")
			case !matched:
				r.Failures = append(r.Failures, best...)
			}
		}
		r.OK = len(r.Failures) == 0
		res = append(res, r)
	}
	return res
}
