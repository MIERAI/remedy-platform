package main

// Knobs of the accuracy gate's cold start (gate.cold_start, design §5「冷启动」; decided 2026-12-17). Unset = as before,
// byte for byte.
//
//	ZOO_GATE_COLDSTART=on       the config's gate block loses lab_bypass and gets cold_start: true (needs
//	                            ZOO_REVERT_ONLY_CAUSE=on, as the platform does). A model conclusion the gate stops only
//	                            for too few samples, whose fix reverts the platform-found commit, opens a low-trust draft.
//	ZOO_COLDSTART_MERGER=careful | all
//	                            the runner plays the human who reviews the cold-start PRs (only those; other PRs as
//	                            before): careful = merges when the answer key accepts the diagnosis and expects a revert
//	                            (expect.fix rollback / gitops/revert-change for that category), else closes it with
//	                            "诊断错" / "修法错"; all = merges every one (a rubber stamp). The answer key is read only
//	                            here, at the merge step: the diagnosis and every platform decision never see it. It also
//	                            merges the scenario's ledger PRs as the platform wrote them (the human who looked) and
//	                            answers the spot checks (label_source audit) from the answer key, in both modes (the
//	                            audit forces a real judgment). Needs ZOO_GATE_COLDSTART=on and ZOO_LEDGER_LABEL=off (the
//	                            runner's own answer-key labels would stand in for the merge labels).
//	ZOO_LEDGER_SEED=<dir>       before the first scenario, the outcomes under <dir>/outcomes (runner -collect-outcomes)
//	                            that the zoo ledger lacks are committed onto its default branch: a ledger chained across
//	                            runs (with ZOO_LEDGER_EXPORT=on writing the next link). Absolute path.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"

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

// mergerVerdict: what the merger does with a cold-start PR of category in scenario s. careful: merge only when the
// answer key accepts the category and expects a revert for it; the closing reason says which was wrong.
func mergerVerdict(mode string, s *Scenario, category string) (merge bool, reason string) {
	if mode == mergerAll {
		return true, ""
	}
	if !s.accepts(category) {
		return false, i18n.T("coldstart.reject-diagnosis") + ": " + i18n.T("zoo.coldstart.reject", s.ID, category)
	}
	if !revertExpected(s, category) {
		return false, i18n.T("coldstart.reject-fix") + ": " + i18n.T("zoo.coldstart.reject", s.ID, category)
	}
	return true, ""
}

// revertExpected: the answer key's fix for category is a revert of the commit (rollback, gitops/revert-change).
func revertExpected(s *Scenario, category string) bool {
	revert := func(f string) bool { return f == "rollback" || f == "gitops/revert-change" }
	for _, a := range s.Expect.Also {
		if a.Category == category {
			return revert(a.Fix)
		}
	}
	return revert(s.Expect.Fix)
}

// reviewColdStart: the merger's decision on a cold-start PR (merge, or close with the reason). Returns what it did.
func (r *runner) reviewColdStart(ctx context.Context, dir string, s *Scenario, inc port.Incident) (string, error) {
	category := ""
	if inc.Diagnosis != nil && inc.Diagnosis.Conclusion != nil {
		category = inc.Diagnosis.Conclusion.Category
	}
	merge, reason := mergerVerdict(coldStartMerger(), s, category)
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
// the answer key (ZOO_COLDSTART_MERGER).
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
			if i < len(res.Incidents) && res.Incidents[i].Correct && revertExpected(s, e.Outcome.Category) {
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
