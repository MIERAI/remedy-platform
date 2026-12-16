package main

// Knobs of the knowledge loop (closed loop round 0, design §7.6): learned entries, their runtime status, and a ledger
// the experiment can read across batches. Unset = as before, byte for byte.
//
//	ZOO_KNOWLEDGE_DIR=<dir>    learned entries: <dir>/rules (rule files with knowledge/v1 envelopes) joins `rules:`,
//	                           and knowledge_runtime: {shadow: true} is on (statuses count: a shadow entry is only
//	                           recorded, a demoted one not evaluated); <dir>/overrides.yaml, when present, is the
//	                           override file. The queue ships a job's `knowledge:` directory and sets it.
//	ZOO_KNOWLEDGE_SHADOW=on    knowledge_runtime: {shadow: true} without learned entries (the control arm runs with
//	                           the same switch as the learning arm). off together with ZOO_KNOWLEDGE_DIR is an error.
//	ZOO_LEDGER_LABEL=off       the runner writes no ground-truth label (and no stand-in outcome) into the zoo ledger:
//	                           the ledger holds only what the platform itself recorded, so learn / stats see only the
//	                           platform's own verification (the answer key stays an external referee, in results.json).
//	ZOO_LEDGER_EXPORT=on       after each scenario, the outcomes of its incidents (merged or on an open ledger PR) are
//	                           copied to <out>/<scenario>/ledger/outcomes/<yyyy>/<key>.json; the batch archive brings
//	                           them home, and `runner -collect-outcomes DIR <run dirs>` merges them into one
//	                           experiment ledger directory (remedy knowledge stats --dir / screen --dir).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/ledger"
	"github.com/MIERAI/remedy-platform/internal/port"
)

var rulesLineRe = regexp.MustCompile(`(?m)^rules: \[(.*)\]\s*$`)

// knowledgeOn applies ZOO_KNOWLEDGE_DIR / ZOO_KNOWLEDGE_SHADOW and checks ZOO_LEDGER_LABEL / ZOO_LEDGER_EXPORT.
func knowledgeOn(rendered string, getenv func(string) string) (string, error) {
	for _, env := range []string{"ZOO_LEDGER_LABEL", "ZOO_LEDGER_EXPORT"} {
		if _, err := onOff(getenv, env); err != nil {
			return "", err
		}
	}
	shadow, err := onOff(getenv, "ZOO_KNOWLEDGE_SHADOW")
	if err != nil {
		return "", err
	}
	dir := strings.TrimSpace(getenv("ZOO_KNOWLEDGE_DIR"))
	if dir == "" && shadow != "on" {
		return rendered, nil
	}
	if regexp.MustCompile(`(?m)^knowledge_runtime:`).MatchString(rendered) {
		return "", fmt.Errorf("ZOO_KNOWLEDGE_*: the config already has a knowledge_runtime: section")
	}
	section := "knowledge_runtime: {shadow: true}"
	if dir != "" {
		if shadow == "off" {
			return "", fmt.Errorf("ZOO_KNOWLEDGE_DIR needs knowledge_runtime.shadow: ZOO_KNOWLEDGE_SHADOW=off refused")
		}
		if !filepath.IsAbs(dir) {
			return "", fmt.Errorf("ZOO_KNOWLEDGE_DIR=%q: want an absolute path", dir)
		}
		rules := filepath.Join(dir, "rules")
		if st, err := os.Stat(rules); err != nil || !st.IsDir() {
			return "", fmt.Errorf("ZOO_KNOWLEDGE_DIR: %s is not a directory", rules)
		}
		m := rulesLineRe.FindStringSubmatchIndex(rendered)
		if m == nil {
			return "", fmt.Errorf("ZOO_KNOWLEDGE_DIR: the config has no one-line rules: [...] list")
		}
		inner := strings.TrimSpace(rendered[m[2]:m[3]])
		q, _ := json.Marshal(rules)
		if inner != "" {
			inner += ", "
		}
		rendered = rendered[:m[2]] + inner + string(q) + rendered[m[3]:]
		ov := filepath.Join(dir, "overrides.yaml")
		if _, err := os.Stat(ov); err == nil {
			qo, _ := json.Marshal(ov)
			section = "knowledge_runtime: {shadow: true, overrides: " + string(qo) + "}"
		}
	}
	return appendTop(rendered, section), nil
}

func ledgerLabelOff() bool { return strings.TrimSpace(os.Getenv("ZOO_LEDGER_LABEL")) == "off" }
func ledgerExportOn() bool { return strings.TrimSpace(os.Getenv("ZOO_LEDGER_EXPORT")) == "on" }

// exportLedger: ZOO_LEDGER_EXPORT=on copies the outcomes of the scenario's incidents to <out>/<scenario>/ledger.
func (r *runner) exportLedger(ctx context.Context, s *Scenario, res *Result, incs []port.Incident) {
	if !ledgerExportOn() || len(incs) == 0 {
		return
	}
	entries, err := ledger.New(localgit.New(), filepath.Join(r.work, "ledger")).Entries(ctx)
	if err != nil {
		res.Errors = append(res.Errors, "ledger export: "+err.Error())
		return
	}
	mine := map[string]bool{}
	for _, inc := range incs {
		mine[inc.ID] = true
	}
	for _, e := range entries {
		if !mine[e.Outcome.Incident] {
			continue
		}
		if err := writeOutcome(filepath.Join(r.out, s.ID, "ledger"), e.Outcome); err != nil {
			res.Errors = append(res.Errors, "ledger export: "+err.Error())
		}
	}
}

func writeOutcome(dir string, o contract.Outcome) error {
	p := filepath.Join(dir, filepath.FromSlash(ledger.OutcomePath(o)))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, append(b, '\n'), 0o644)
}

// collectOutcomes merges the exported outcomes under the run directories (any depth: */ledger/outcomes/**.json)
// into <into>/outcomes. The same file twice is kept once; two different outcomes under one key are an error.
func collectOutcomes(into string, runDirs []string) (int, error) {
	n := 0
	for _, root := range runDirs {
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(p, ".json") || !strings.Contains(filepath.ToSlash(p), "/ledger/outcomes/") {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			var o contract.Outcome
			if err := json.Unmarshal(b, &o); err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			dst := filepath.Join(into, filepath.FromSlash(ledger.OutcomePath(o)))
			if old, err := os.ReadFile(dst); err == nil {
				if string(old) != string(b) {
					return fmt.Errorf("%s: another outcome already collected as %s", p, dst)
				}
				return nil
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			n++
			return os.WriteFile(dst, b, 0o644)
		})
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
