package diagnose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
)

// LoadCase reads one case/v1 JSON file (unknown fields are an error).
func LoadCase(path string) (*contract.Case, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c contract.Case
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.Schema != contract.SchemaCase {
		return nil, fmt.Errorf("%s: schema must be %q, got %q", path, contract.SchemaCase, c.Schema)
	}
	if c.ID == "" {
		return nil, fmt.Errorf("%s: id is required", path)
	}
	if (c.Expect.Rule == "") == !c.Expect.NoMatch {
		return nil, fmt.Errorf("%s: expect needs exactly one of rule / no_match", path)
	}
	if c.Symptom.ID == "" {
		c.Symptom.ID = c.ID
	}
	return &c, nil
}

// LoadCases reads every *.json in dir, sorted by file name; case ids must be unique.
func LoadCases(dir string) ([]*contract.Case, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var out []*contract.Case
	var errs []error
	seen := map[string]string{}
	for _, f := range files {
		c, err := LoadCase(f)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if prev, dup := seen[c.ID]; dup {
			errs = append(errs, fmt.Errorf("%s: duplicate case id %q (also in %s)", f, c.ID, prev))
			continue
		}
		seen[c.ID] = f
		out = append(out, c)
	}
	return out, errors.Join(errs...)
}

// CaseResult: one case replayed against a rule set.
type CaseResult struct {
	Case      *contract.Case
	Diagnosis contract.Diagnosis
	Rules     []RuleResult
	Err       error  // replay error (source drift, priority tie, ...)
	Failure   string // expectation not met ("" = pass)
}

func (r CaseResult) OK() bool { return r.Err == nil && r.Failure == "" }

// RunCase replays a case offline: evidence comes only from the case (no fallback, no gate).
func RunCase(ctx context.Context, set *rule.Set, c *contract.Case) CaseResult {
	at := c.Symptom.StartsAt
	if at.IsZero() {
		at = time.Unix(0, 0).UTC()
	}
	e := &Engine{Rules: set, Sources: casesrc.NewSources(c), Now: func() time.Time { return at }}
	d, rules, err := e.Trace(ctx, c.Symptom)
	res := CaseResult{Case: c, Diagnosis: d, Rules: rules, Err: err}
	if err != nil {
		return res
	}
	x := c.Expect
	switch {
	case x.NoMatch && d.Conclusion != nil:
		res.Failure = fmt.Sprintf("期望不命中任何规则, 实际命中 %s", d.Rule)
	case x.Rule != "" && d.Rule != x.Rule:
		got := d.Rule
		if got == "" {
			got = "(无) " + d.Reason
		}
		res.Failure = fmt.Sprintf("期望命中 %s, 实际 %s", x.Rule, got)
	case x.Category != "" && (d.Conclusion == nil || d.Conclusion.Category != x.Category):
		res.Failure = fmt.Sprintf("期望类别 %s, 实际 %v", x.Category, conclusionField(d, "category"))
	case x.Layer != "" && (d.Conclusion == nil || d.Conclusion.Layer != x.Layer):
		res.Failure = fmt.Sprintf("期望层 %s, 实际 %v", x.Layer, conclusionField(d, "layer"))
	}
	return res
}

func conclusionField(d contract.Diagnosis, f string) string {
	if d.Conclusion == nil {
		return "(无结论)"
	}
	if f == "layer" {
		return string(d.Conclusion.Layer)
	}
	return d.Conclusion.Category
}

// Coverage checks design §4.1: every rule has at least one hit case (expect.rule = the rule, and it
// passes) and at least one no-hit case (the rule applied to the symptom, was evaluated and did not
// match). Results must come from RunCase over the same set.
func Coverage(set *rule.Set, results []CaseResult) []string {
	hit := map[string]bool{}
	miss := map[string]bool{}
	for _, r := range results {
		if !r.OK() {
			continue
		}
		if r.Case.Expect.Rule != "" {
			hit[r.Case.Expect.Rule] = true
		}
		for _, rr := range r.Rules {
			if rr.Applicable && !rr.Matched && rr.Evidence != nil {
				miss[rr.Rule] = true
			}
		}
	}
	var out []string
	for _, r := range set.Rules {
		if !hit[r.ID] {
			out = append(out, r.ID+": 没有命中案例")
		}
		if !miss[r.ID] {
			out = append(out, r.ID+": 没有不命中案例(规则适用、求值后不命中)")
		}
	}
	return out
}
