// Command score: scores zoo result directories against a private KEY.
//
//	go run ./e2e/zoo/score -key [SET=]KEY.tsv [-key ...] [-policy policy.tsv] [-md out.md] [-json out.json] [-ref LABEL] [-marker NAME=STRING]... LABEL[@SET]=DIR [LABEL[@SET]=DIR ...]
//
// Each LABEL=DIR is one run (a results directory written by the zoo runner: results.json plus one directory per
// scenario with incidents.json). The same LABEL given more than once is a set of repeats of one arm: they get a
// per-scenario pass rate and a spread, and every other arm is compared with the reference arm (first label, or
// -ref) scenario by scenario. The KEY is private data given by path; nothing of it or of the results is stored here.
//
// KEY.tsv columns: id, W, W_alt, O, O_alt, expected_action, and optionally root (target name(s) of the root of a
// cascade). The policy file (optional) overrides what each expected_action means; see policy.go. Optional T2 columns
// (set, root_cause, technically_preferred_action, policy_allowed_action, expected_platform_behavior, gap): a row with
// policy_allowed_action is judged on the action layers, with the expected_action verdict kept beside it (layered.go).
//
// Several KEY files (one per scenario set; ids repeat between sets) are given as repeated -key [SET=]PATH, the set
// name taken from the prefix or else from the file's set column; each run then names its set as LABEL@SET=DIR. With
// a single KEY, LABEL=DIR is scored against it.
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
	Key       string `json:"key"`
	Yardstick string `json:"yardstick"` // version of the consensus rule
	// DriftTable: "taxonomy-v2" when -drift-table v2 read a config_drift conclusion's W from the platform's one drift
	// table (axisrules.WhereOfDriftV2); absent = the frozen yardstick-v1 table (driftWhere).
	DriftTable  string       `json:"drift_table,omitempty"`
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
	var keyArgs keyFlags
	fs.Var(&keyArgs, "key", "KEY.tsv (private; required); repeat as [SET=]PATH for several sets and name each run's set as LABEL@SET=DIR")
	polPath := fs.String("policy", "", "optional action policy TSV (expected_action<TAB>kind<TAB>ops)")
	mdOut := fs.String("md", "", "write the Markdown report here (default: stdout)")
	jsonPath := fs.String("json", "", "write the machine-readable report here")
	ref := fs.String("ref", "", "reference arm for the side-by-side comparison (default: the first label)")
	driftTable := fs.String("drift-table", "v1", "W of a config_drift conclusion from the drift diffs: v1 (the frozen yardstick-v1 table) | v2 (the platform's one table, taxonomy contract v0.2)")
	var markers markerFlag
	fs.Var(&markers, "marker", "NAME=STRING (repeatable): count the runs per scenario whose incidents.json contains STRING")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch *driftTable {
	case "v1":
		driftV2 = false
	case "v2":
		driftV2 = true
	default:
		return fmt.Errorf("-drift-table %q: v1 | v2", *driftTable)
	}
	dtName := ""
	if driftV2 {
		dtName = driftTableV2
	}
	var runs multi
	for _, a := range fs.Args() {
		if err := runs.Set(a); err != nil {
			return err
		}
	}
	if len(keyArgs) == 0 || len(runs) == 0 {
		return fmt.Errorf("usage: score -key [SET=]KEY.tsv [-key ...] [-policy P.tsv] [-md out.md] [-json out.json] [-ref LABEL] [-marker NAME=STRING]... LABEL[@SET]=DIR [LABEL[@SET]=DIR ...]")
	}
	store, err := loadKeys(keyArgs)
	if err != nil {
		return err
	}
	pol, err := loadPolicy(*polPath)
	if err != nil {
		return err
	}
	arms, err := scoreArmsKeys(runs, store, pol, markers)
	if err != nil {
		return err
	}
	cmps, err := compareAll(arms, *ref)
	if err != nil {
		return err
	}
	md := render(arms, cmps, store.names())
	if *mdOut != "" {
		if err := os.WriteFile(*mdOut, []byte(md), 0o644); err != nil {
			return err
		}
	} else {
		fmt.Fprint(stdout, md)
	}
	if *jsonPath != "" {
		b, err := json.MarshalIndent(jsonOut{Key: store.names(), Yardstick: yardstickVersion, DriftTable: dtName, Arms: arms, Comparisons: cmps}, "", " ")
		if err != nil {
			return err
		}
		return os.WriteFile(*jsonPath, b, 0o644)
	}
	return nil
}

// scoreArms: one KEY for every run.
func scoreArms(runs multi, key map[string]keyRow, order []string, pol map[string]policyRule, markers []marker) ([]*arm, error) {
	return scoreArmsKeys(runs, keyStore{{Rows: key, Order: order}}, pol, markers)
}

// scoreArmsKeys: every run is scored against the KEY of its own set (LABEL@SET=DIR; without @SET the only KEY).
func scoreArmsKeys(runs multi, store keyStore, pol map[string]policyRule, markers []marker) ([]*arm, error) {
	var arms []*arm
	idx := map[string]*arm{}
	setOf := map[string]string{}
	for _, r := range runs {
		label, set := splitLabel(r.label)
		ks, err := store.pick(set)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.label, err)
		}
		if prev, ok := setOf[label]; ok && prev != ks.Name {
			return nil, fmt.Errorf("label %q is used with two sets (%q and %q): repeats of one arm share one set", label, prev, ks.Name)
		}
		setOf[label] = ks.Name
		lr, err := loadRun(r.dir)
		if err != nil {
			return nil, err
		}
		a := idx[label]
		if a == nil {
			a = &arm{Label: label}
			idx[label] = a
			arms = append(arms, a)
		}
		rows := scoreRun(lr, ks.Rows, ks.Order, pol)
		applyMarkers(lr.Dir, rows, markers)
		a.Runs = append(a.Runs, &runReport{Dir: filepath.Base(r.dir), Set: set, Model: lr.File.Model, Remedy: lr.File.Remedy, Scenarios: rows, Summary: summarize(rows)})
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

// keySet: the KEY of one scenario set. Ids repeat between sets, so KEYs are loaded per set and looked up by
// (set, id), never merged into one map.
type keySet struct {
	Name  string
	Path  string
	Rows  map[string]keyRow
	Order []string
}

type keyStore []keySet

type keyFlags []string

func (k *keyFlags) String() string { return strings.Join(*k, ",") }

func (k *keyFlags) Set(v string) error {
	*k = append(*k, v)
	return nil
}

// loadKeys: each argument is [SET=]PATH. The set is the prefix, else the value of the file's set column (the same on
// every row), else "" (a single anonymous KEY).
func loadKeys(args []string) (keyStore, error) {
	var out keyStore
	for _, a := range args {
		name, path := "", a
		if n, p, ok := strings.Cut(a, "="); ok && n != "" && !strings.ContainsAny(n, "/\\.") {
			name, path = n, p
		}
		rows, order, err := loadKey(path)
		if err != nil {
			return nil, err
		}
		col := ""
		for _, id := range order {
			if s := rows[id].Set; s != "" {
				if col != "" && s != col {
					return nil, fmt.Errorf("%s: rows of two sets (%q and %q) in one KEY file", path, col, s)
				}
				col = s
			}
		}
		switch {
		case name == "":
			name = col
		case col != "" && col != name:
			return nil, fmt.Errorf("%s: named set %q but the file's set column says %q", path, name, col)
		}
		for _, o := range out {
			if o.Name == name {
				return nil, fmt.Errorf("%s: set %q is already loaded from %s", path, name, o.Path)
			}
		}
		out = append(out, keySet{Name: name, Path: path, Rows: rows, Order: order})
	}
	return out, nil
}

// pick: the KEY of the named set; no name: the only KEY.
func (s keyStore) pick(set string) (keySet, error) {
	if set == "" {
		if len(s) == 1 {
			return s[0], nil
		}
		return keySet{}, fmt.Errorf("%d KEY files are loaded: name the set of this run as LABEL@SET=DIR", len(s))
	}
	for _, k := range s {
		if k.Name == set {
			return k, nil
		}
	}
	return keySet{}, fmt.Errorf("no KEY for set %q", set)
}

// names: the base names of the KEY files, for the report header.
func (s keyStore) names() string {
	var n []string
	for _, k := range s {
		n = append(n, filepath.Base(k.Path))
	}
	return strings.Join(n, ", ")
}

// splitLabel: "LABEL@SET" -> LABEL, SET.
func splitLabel(l string) (label, set string) {
	label, set, _ = strings.Cut(l, "@")
	return
}
