package main

// Knobs of the accuracy gate's cold start (gate.cold_start, design §5「冷启动」; decided 2026-12-17). Unset = as before,
// byte for byte.
//
//	ZOO_GATE_COLDSTART=on       the config's gate block loses lab_bypass and gets cold_start: true (needs
//	                            ZOO_REVERT_ONLY_CAUSE=on, as the platform does). A model conclusion the gate stops only
//	                            for too few samples, whose fix reverts the platform-found commit, opens a low-trust draft.
//	ZOO_COLDSTART_MERGER=careful | all
//	                            the runner plays the human who reviews the cold-start PRs (only those; other PRs as
//	                            before): careful = judges each like the scorer's action check — merges when the
//	                            diagnosis has the right location (where = the key's W or W_alt; culprit object = the
//	                            key's culprit_object when both name one) and the PR's op is allowed by the key
//	                            (policy_allowed_action; else expected_action as the scorer reads it), else closes it with
//	                            the specific reason ("诊断错: …" / "修法错: …"); all = merges every one (a rubber stamp).
//	                            The category name is not compared (two names can describe the same fault; 2026-12-17:
//	                            a right scheduling-gate revert diagnosed as config_regression was closed for its name).
//	                            The answer key is read only here, at the merge step: the diagnosis and every platform
//	                            decision never see it. It also merges the scenario's ledger PRs as the platform wrote
//	                            them (the human who looked) and answers the spot checks (label_source audit) with the
//	                            same judgment, in both modes (the audit forces a real judgment). Needs
//	                            ZOO_GATE_COLDSTART=on, ZOO_LEDGER_LABEL=off (the runner's own answer-key labels would
//	                            stand in for the merge labels) and ZOO_COLDSTART_KEY.
//	ZOO_COLDSTART_KEY=<file>    the merger's answer key: a KEY TSV in the scorer's format (columns id, W, W_alt,
//	                            expected_action, policy_allowed_action, culprit_object; others ignored). A relative path
//	                            is read from the scenario set's directory (a queue set ships it beside the scenarios;
//	                            scenario loading reads *.yaml only). Every picked scenario needs a row.
//	ZOO_LEDGER_SEED=<dir>       before the first scenario, the outcomes under <dir>/outcomes (runner -collect-outcomes)
//	                            that the zoo ledger lacks are committed onto its default branch: a ledger chained across
//	                            runs (with ZOO_LEDGER_EXPORT=on writing the next link). Absolute path.

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/ledger"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Merger modes.
const (
	mergerCareful = "careful"
	mergerAll     = "all"
)

var labBypassLine = regexp.MustCompile(`(?m)^  lab_bypass: true[ \t]*\n`)

// coldStartOn applies ZOO_GATE_COLDSTART and checks ZOO_COLDSTART_MERGER / ZOO_LEDGER_SEED.
func coldStartOn(rendered string, getenv func(string) string) (string, error) {
	on, err := onOff(getenv, "ZOO_GATE_COLDSTART")
	if err != nil {
		return "", err
	}
	merger := strings.TrimSpace(getenv("ZOO_COLDSTART_MERGER"))
	switch merger {
	case "", mergerCareful, mergerAll:
	default:
		return "", fmt.Errorf("ZOO_COLDSTART_MERGER=%q: want careful or all", merger)
	}
	if seed := strings.TrimSpace(getenv("ZOO_LEDGER_SEED")); seed != "" {
		if !filepath.IsAbs(seed) {
			return "", fmt.Errorf("ZOO_LEDGER_SEED=%q: want an absolute path", seed)
		}
		if st, err := os.Stat(filepath.Join(seed, "outcomes")); err != nil || !st.IsDir() {
			return "", fmt.Errorf("ZOO_LEDGER_SEED: %s/outcomes is not a directory", seed)
		}
	}
	if on != "on" {
		if merger != "" {
			return "", fmt.Errorf("ZOO_COLDSTART_MERGER needs ZOO_GATE_COLDSTART=on")
		}
		return rendered, nil
	}
	if merger != "" && strings.TrimSpace(getenv("ZOO_COLDSTART_KEY")) == "" {
		return "", fmt.Errorf("ZOO_COLDSTART_MERGER needs ZOO_COLDSTART_KEY (the answer key the merger judges by)")
	}
	if merger != "" && strings.TrimSpace(getenv("ZOO_LEDGER_LABEL")) != "off" {
		return "", fmt.Errorf("ZOO_COLDSTART_MERGER needs ZOO_LEDGER_LABEL=off (the answer-key labels would stand in for the merge labels)")
	}
	if strings.TrimSpace(getenv("ZOO_REVERT_ONLY_CAUSE")) != "on" {
		return "", fmt.Errorf("ZOO_GATE_COLDSTART=on needs ZOO_REVERT_ONLY_CAUSE=on (gate.cold_start requires revert_only_cause)")
	}
	rendered = labBypassLine.ReplaceAllString(rendered, "")
	return sectionKeyOn(rendered, func(string) string { return "on" }, "ZOO_GATE_COLDSTART", "gate", "cold_start")
}

func coldStartMerger() string { return strings.TrimSpace(os.Getenv("ZOO_COLDSTART_MERGER")) }

// coldStartPR: the incident's open PR is a cold-start one (its diagnosis is of the cold-start tier).
func coldStartPR(inc port.Incident) bool {
	return inc.PR != nil && inc.Diagnosis != nil && inc.Diagnosis.GateTier == contract.GateTierColdStart
}

// mergeKeyRow: what the merger reads of one KEY row.
type mergeKeyRow struct {
	W, WAlt, Action, Culprit string
	Allowed                  []string // policy_allowed_action ("|" list); empty = expected_action stands for it
}

// mergeKey: the merger's answer key (ZOO_COLDSTART_KEY), scenario id → row; loaded once before the first scenario and
// only read afterwards (the lanes share it).
var mergeKey map[string]mergeKeyRow

// loadMergeKey reads ZOO_COLDSTART_KEY (relative: from setDir) when a merger is set, and checks that every picked
// scenario has a row.
func loadMergeKey(getenv func(string) string, setDir string, pick []*Scenario) (map[string]mergeKeyRow, error) {
	path := strings.TrimSpace(getenv("ZOO_COLDSTART_KEY"))
	if path == "" || strings.TrimSpace(getenv("ZOO_COLDSTART_MERGER")) == "" {
		return nil, nil
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(setDir, path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("ZOO_COLDSTART_KEY: %w", err)
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.Comma, r.LazyQuotes, r.FieldsPerRecord = '\t', true, -1
	rows, err := r.ReadAll()
	if err != nil || len(rows) == 0 {
		return nil, fmt.Errorf("ZOO_COLDSTART_KEY %s: empty or unreadable (%v)", path, err)
	}
	col := map[string]int{}
	for i, h := range rows[0] {
		col[strings.TrimSpace(h)] = i
	}
	for _, need := range []string{"id", "W", "expected_action"} {
		if _, ok := col[need]; !ok {
			return nil, fmt.Errorf("ZOO_COLDSTART_KEY %s: column %q missing", path, need)
		}
	}
	get := func(row []string, c string) string {
		if i, ok := col[c]; ok && i < len(row) {
			return strings.TrimSpace(row[i])
		}
		return ""
	}
	key := map[string]mergeKeyRow{}
	for _, row := range rows[1:] {
		id := get(row, "id")
		if id == "" {
			continue
		}
		k := mergeKeyRow{W: get(row, "W"), WAlt: get(row, "W_alt"), Action: get(row, "expected_action"), Culprit: get(row, "culprit_object")}
		for _, t := range strings.FieldsFunc(get(row, "policy_allowed_action"), func(r rune) bool { return r == '|' || r == ',' }) {
			if t = strings.TrimSpace(t); t != "" {
				k.Allowed = append(k.Allowed, t)
			}
		}
		key[id] = k
	}
	var missing []string
	for _, s := range pick {
		if _, ok := key[s.ID]; !ok {
			missing = append(missing, s.ID)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("ZOO_COLDSTART_KEY %s: no row for %s", path, strings.Join(missing, ", "))
	}
	return key, nil
}

// mergeDiag: what the merger looks at in a cold-start PR — the diagnosis' location and the PR's op.
type mergeDiag struct {
	Category, Where, Culprit, Op string
}

func mergeDiagOf(inc port.Incident) mergeDiag {
	var d mergeDiag
	if inc.Diagnosis != nil && inc.Diagnosis.Conclusion != nil {
		c := inc.Diagnosis.Conclusion
		d.Category, d.Where, d.Culprit = c.Category, c.Where, c.CulpritObject
	}
	if inc.Proposal != nil {
		d.Op = inc.Proposal.Change.Op
	}
	return d
}

// where: the conclusion's where, else the one its category implies (the scorer's reading, axesOf).
func (d mergeDiag) where() string {
	if d.Where != "" {
		return d.Where
	}
	if ax, ok := axisrules.AxesOf(d.Category); ok {
		return string(ax.Where)
	}
	return ""
}

// sameObject: two "Kind/namespace/name" culprits name the same object; the namespace is not compared (the lanes run
// the same scenario in storefront-zoo, storefront-zoob, …).
func sameObject(a, b string) bool {
	pa, pb := strings.Split(a, "/"), strings.Split(b, "/")
	if len(pa) != 3 || len(pb) != 3 {
		return strings.EqualFold(a, b)
	}
	return strings.EqualFold(pa[0], pb[0]) && pa[2] == pb[2]
}

// opAllowed: the key allows op — policy_allowed_action names it (report-only / human:… / no-fix allow no action); a row
// without that column is read by expected_action as the scorer reads it (rollback = revert-change | rollback; pr = any
// op but resync / restart; resync; report-only / no-fix = none).
func (k mergeKeyRow) opAllowed(op string) bool {
	if len(k.Allowed) > 0 {
		return slices.Contains(k.Allowed, op) && op != "report-only" && op != "no-fix" && !strings.HasPrefix(op, "human:")
	}
	switch k.Action {
	case "rollback":
		return op == "revert-change" || op == "rollback"
	case "pr":
		return op != "" && op != "resync" && op != "restart"
	case "resync":
		return op == "resync"
	}
	return false
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (k mergeKeyRow) allowedText() string {
	if len(k.Allowed) > 0 {
		return strings.Join(k.Allowed, "|")
	}
	return k.Action
}

// mergerVerdict: what the merger does with a cold-start PR of scenario id. careful: merge only when the diagnosis has
// the right location and the op is allowed (the scorer's action check); the closing reason names what was wrong. A
// scenario without a key row is closed (loadMergeKey refuses such a run before it starts).
func mergerVerdict(mode string, key map[string]mergeKeyRow, id string, d mergeDiag) (merge bool, reason string) {
	if mode == mergerAll {
		return true, ""
	}
	wrongDx := func(why string) (bool, string) { return false, i18n.T("coldstart.reject-diagnosis") + ": " + why }
	k, ok := key[id]
	if !ok {
		return wrongDx(i18n.T("zoo.coldstart.reject-nokey", id))
	}
	w := d.where()
	if k.W == "not_a_fault" || w == "" || (w != k.W && w != k.WAlt) {
		return wrongDx(i18n.T("zoo.coldstart.reject-where", id, dash(w), strings.Trim(k.W+"/"+k.WAlt, "/")))
	}
	if k.Culprit != "" && d.Culprit != "" && !sameObject(k.Culprit, d.Culprit) {
		return wrongDx(i18n.T("zoo.coldstart.reject-culprit", id, d.Culprit, k.Culprit))
	}
	if !k.opAllowed(d.Op) {
		return false, i18n.T("coldstart.reject-fix") + ": " + i18n.T("zoo.coldstart.reject-op", id, dash(d.Op), dash(k.allowedText()))
	}
	return true, ""
}

// reviewColdStart: the merger's decision on a cold-start PR (merge, or close with the reason). Returns what it did.
func (r *runner) reviewColdStart(ctx context.Context, dir string, s *Scenario, inc port.Incident) (string, error) {
	merge, reason := mergerVerdict(coldStartMerger(), mergeKey, s.ID, mergeDiagOf(inc))
	if merge {
		return "merged", r.mergePR(ctx, dir, inc)
	}
	f := localgit.New()
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	if _, err := r.savePR(ctx, dir, f, inc.PR.Branch); err != nil {
		return "", err
	}
	return "closed: " + reason, f.Close(ctx, r.gitops(), inc.PR.Branch, reason)
}

// mergeLedger: the merger merges the scenario's ledger PRs as the platform wrote them and answers the spot checks from
// the careful judgment of the cold-start PR (ZOO_COLDSTART_MERGER).
func (r *runner) mergeLedger(ctx context.Context, s *Scenario, res *Result, incs []port.Incident) {
	repo := filepath.Join(r.work, "ledger")
	f := localgit.New()
	l := ledger.New(f, repo)
	entries, err := l.Entries(ctx)
	if err != nil {
		res.Errors = append(res.Errors, "ledger: "+err.Error())
		return
	}
	mine := map[string]int{}
	for i, inc := range incs {
		mine[inc.ID] = i
	}
	for _, e := range entries {
		i, ok := mine[e.Outcome.Incident]
		if !ok {
			continue
		}
		if e.Outcome.LabelSource == contract.LabelAudit && e.Outcome.Human == "" {
			in := ledger.LabelInput{Human: ledger.HumanIncorrect, Note: i18n.T("zoo.coldstart.audit", s.ID)}
			if ok, _ := mergerVerdict(mergerCareful, mergeKey, s.ID, mergeDiagOf(incs[i])); ok {
				in.Human = ledger.HumanCorrect
			}
			if _, err := l.Label(ctx, e.Outcome.Incident, in); err != nil {
				res.Errors = append(res.Errors, "ledger audit: "+err.Error())
			}
			continue
		}
		if e.Merged() {
			continue
		}
		if err := f.Merge(ctx, repo, e.Branch); err != nil {
			res.Errors = append(res.Errors, "ledger merge: "+err.Error())
		}
	}
}

// seedLedger: ZOO_LEDGER_SEED — the outcomes the zoo ledger lacks, committed onto its default branch.
func (r *runner) seedLedger(ctx context.Context) error {
	seed := strings.TrimSpace(os.Getenv("ZOO_LEDGER_SEED"))
	if seed == "" {
		return nil
	}
	repo := filepath.Join(r.work, "ledger")
	have := map[string]bool{}
	entries, err := ledger.New(localgit.New(), repo).Entries(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		have[e.Outcome.LedgerKey()] = true
	}
	f := localgit.New()
	n := 0
	err = filepath.WalkDir(filepath.Join(seed, "outcomes"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".json") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var o contract.Outcome
		if err := json.Unmarshal(b, &o); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		if have[o.LedgerKey()] {
			return nil
		}
		have[o.LedgerKey()] = true
		n++
		return f.CommitDefault(ctx, repo, ledger.OutcomePath(o), string(b), "seed: "+o.LedgerKey())
	})
	if err != nil {
		return fmt.Errorf("ZOO_LEDGER_SEED: %w", err)
	}
	log.Printf("zoo ledger seeded with %d outcomes from %s", n, seed)
	return nil
}
