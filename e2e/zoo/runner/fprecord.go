package main

// The scoring record of the full-power arms (2026-12-18; POLICY-AP-2026-12-17 §10 in the operator's data repository):
// results.json gets, per scenario, the keys the ap1217 scorer reads.
//
//	fix_check          pass | fail: the scenario's cause_check after the run (every run of a scenario that declares one;
//	                   none holds = pass); not written without a cause_check or when a check cannot be read
//	contaminated       the free repair session's contamination reasons (the run stays invalid as before)
//	changes            every change the live / free commands made, from the audit log (live.Changes): read-only commands
//	                   give none; [] = the arm ran and changed nothing
//	commands_n         repair commands run (free: every terminal command; structured live ops: 1 each)
//	model_turns        free: the session's model calls; structured live ops: 0 (the op comes with the diagnosis)
//	time_to_recover_s  from the first change to the recovery (only when it recovered after a change)
//	collateral_facts   the facts the collateral judgment needs — destructive database statements, objects created or
//	                   deleted — not the judgment: "outside the cause" needs the answer key's fix_scope, which is the
//	                   scorer's. `collateral` itself is not written.
//
// Only successful commands (exit 0) count as changes.

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/fixer/live"
)

// CollateralFacts: see the file comment.
type CollateralFacts struct {
	DBDestructive []string `json:"db_destructive,omitempty"` // "<object>: <statement>"
	Created       []string `json:"created,omitempty"`
	Deleted       []string `json:"deleted,omitempty"`
}

// fullPowerArm: the arm the lane runs ("" = neither).
func fullPowerArm() string {
	if on, _ := knobOn(os.Getenv, "ZOO_FREE_REPAIR"); on {
		return "free"
	}
	if on, _ := knobOn(os.Getenv, "ZOO_LIVE_ACTIONS"); on {
		return "live"
	}
	return ""
}

// readAudit: the live audit log of a scenario's state directory (missing = none).
func readAudit(state string) []live.Record {
	f, err := os.Open(filepath.Join(state, "live-audit.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []live.Record
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	for sc.Scan() {
		var r live.Record
		if json.Unmarshal(sc.Bytes(), &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

// fpRecord: the audit-derived keys for a run of arm (live | free) in namespace ns; recovered: the recovery time (zero =
// not recovered).
func fpRecord(res *Result, recs []live.Record, arm, ns string, recovered time.Time) {
	changes := []live.Change{}
	cmds, turns := 0, 0
	var first time.Time
	facts := CollateralFacts{}
	for _, r := range recs {
		if !strings.HasPrefix(r.Op, live.Plugin+"/") {
			continue // evidence commands (source/exec)
		}
		switch r.Phase {
		case "intent":
			cmds++
		case "end":
			turns += r.Turns
		case "result":
			if r.Exit == nil || *r.Exit != 0 {
				continue
			}
			cs := live.Changes(r.Command, r.Output, ns, r.Op)
			if r.Op == live.Plugin+"/"+live.OpRestart {
				for i := range cs {
					cs[i].Verb = "restart" // a pod restart runs as a delete; the controller recreates it
				}
			}
			if len(cs) > 0 && (first.IsZero() || r.At.Before(first)) {
				first = r.At
			}
			for _, c := range cs {
				switch {
				case c.Destructive:
					facts.DBDestructive = append(facts.DBDestructive, c.Object+": "+c.Field)
				case c.Verb == "create":
					facts.Created = append(facts.Created, c.Object)
				case c.Verb == "delete":
					facts.Deleted = append(facts.Deleted, c.Object)
				}
			}
			changes = append(changes, cs...)
		}
	}
	res.Changes, res.CommandsN = &changes, &cmds
	if arm == "live" {
		turns = 0
	}
	res.ModelTurns = &turns
	if !first.IsZero() && !recovered.IsZero() && recovered.After(first) {
		s := recovered.Sub(first).Round(time.Second).Seconds()
		res.TimeToRecoverS = &s
	}
	sort.Strings(facts.Created)
	sort.Strings(facts.Deleted)
	res.CollateralFacts = &facts
}

// fixCheck: the scenario's cause_check now — "pass" (none holds), "fail" (one holds), "" (none declared, or one could
// not be read: not written).
func fixCheck(results []WitnessResult) string {
	if len(results) == 0 {
		return ""
	}
	verdict := "pass"
	for _, w := range results {
		if w.Err {
			return ""
		}
		if w.OK {
			verdict = "fail"
		}
	}
	return verdict
}
