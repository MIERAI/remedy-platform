// Command score: scores zoo result directories against a private KEY.
//
//	go run ./e2e/zoo/score -key KEY.tsv [-policy policy.tsv] [-md out.md] [-json out.json] [-ref LABEL] [-marker NAME=STRING]... LABEL=DIR [LABEL=DIR ...]
//
// Each LABEL=DIR is one run (a results directory written by the zoo runner: results.json plus one directory per
// scenario with incidents.json). The same LABEL given more than once is a set of repeats of one arm: they get a
// per-scenario pass rate and a spread, and every other arm is compared with the reference arm (first label, or
// -ref) scenario by scenario. The KEY is private data given by path; nothing of it or of the results is stored here.
//
// KEY.tsv columns: id, W, W_alt, O, O_alt, expected_action, and optionally root (target name(s) of the root of a
// cascade). The policy file (optional) overrides what each expected_action means; see policy.go.
//
// The KEY's scenarios are the expected set: one without a result in a run directory is reported as "no result" (not
// run / not finished), never as a miss, and is in no denominator. -marker NAME=STRING (repeatable) counts, per
// scenario, the valid runs whose incidents.json contains STRING (and, when state/ai-runs/*.json exist, whose
// context_docs do). The root location is also judged by the consensus of all incidents of a scenario (consensus.go).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type labelled struct{ label, dir string }

type multi []labelled

func (m *multi) String() string { return fmt.Sprint(*m) }

func (m *multi) Set(v string) error {
	l, d, ok := strings.Cut(v, "=")
	if !ok || l == "" || d == "" {
		return fmt.Errorf("want LABEL=DIR, got %q", v)
	}
	*m = append(*m, labelled{l, d})
	return nil
}

// jsonOut is the machine-readable report.
type jsonOut struct {
	Key         string       `json:"key"`
	Yardstick   string       `json:"yardstick"` // version of the consensus rule
	Arms        []*arm       `json:"arms"`
	Comparisons []comparison `json:"comparisons,omitempty"`
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "score:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout *os.File) error {
	fs := flag.NewFlagSet("score", flag.ContinueOnError)
	keyPath := fs.String("key", "", "KEY.tsv (private; required)")
	polPath := fs.String("policy", "", "optional action policy TSV (expected_action<TAB>kind<TAB>ops)")
	mdOut := fs.String("md", "", "write the Markdown report here (default: stdout)")
	jsonPath := fs.String("json", "", "write the machine-readable report here")
	ref := fs.String("ref", "", "reference arm for the side-by-side comparison (default: the first label)")
	var markers markerFlag
	fs.Var(&markers, "marker", "NAME=STRING (repeatable): count the runs per scenario whose incidents.json contains STRING")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var runs multi
	for _, a := range fs.Args() {
		if err := runs.Set(a); err != nil {
			return err
		}
	}
	if *keyPath == "" || len(runs) == 0 {
		return fmt.Errorf("usage: score -key KEY.tsv [-policy P.tsv] [-md out.md] [-json out.json] [-ref LABEL] [-marker NAME=STRING]... LABEL=DIR [LABEL=DIR ...]")
	}
	key, order, err := loadKey(*keyPath)
	if err != nil {
		return err
	}
	pol, err := loadPolicy(*polPath)
	if err != nil {
		return err
	}
	arms, err := scoreArms(runs, key, order, pol, markers)
	if err != nil {
		return err
	}
	cmps, err := compareAll(arms, *ref)
	if err != nil {
		return err
	}
	md := render(arms, cmps, filepath.Base(*keyPath))
	if *mdOut != "" {
		if err := os.WriteFile(*mdOut, []byte(md), 0o644); err != nil {
			return err
		}
	} else {
		fmt.Fprint(stdout, md)
	}
	if *jsonPath != "" {
		b, err := json.MarshalIndent(jsonOut{Key: filepath.Base(*keyPath), Yardstick: yardstickVersion, Arms: arms, Comparisons: cmps}, "", " ")
		if err != nil {
			return err
		}
		return os.WriteFile(*jsonPath, b, 0o644)
	}
	return nil
}

func scoreArms(runs multi, key map[string]keyRow, order []string, pol map[string]policyRule, markers []marker) ([]*arm, error) {
	var arms []*arm
	idx := map[string]*arm{}
	for _, r := range runs {
		lr, err := loadRun(r.dir)
		if err != nil {
			return nil, err
		}
		a := idx[r.label]
		if a == nil {
			a = &arm{Label: r.label}
			idx[r.label] = a
			arms = append(arms, a)
		}
		rows := scoreRun(lr, key, order, pol)
		applyMarkers(lr.Dir, rows, markers)
		a.Runs = append(a.Runs, &runReport{Dir: filepath.Base(r.dir), Model: lr.File.Model, Remedy: lr.File.Remedy, Scenarios: rows, Summary: summarize(rows)})
	}
	for _, a := range arms {
		armRates(a)
		armCard(a)
		armMarkers(a, markers)
	}
	return arms, nil
}

func compareAll(arms []*arm, ref string) ([]comparison, error) {
	if len(arms) < 2 {
		return nil, nil
	}
	r := arms[0]
	if ref != "" {
		r = nil
		for _, a := range arms {
			if a.Label == ref {
				r = a
			}
		}
		if r == nil {
			return nil, fmt.Errorf("-ref %q is not a label of the runs", ref)
		}
	}
	var out []comparison
	for _, a := range arms {
		if a == r {
			continue
		}
		out = append(out, compareArms(r, a, "pass"), compareArms(r, a, "w"), compareArms(r, a, "consensus"))
	}
	return out, nil
}
