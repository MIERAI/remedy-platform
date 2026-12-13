package main

import (
	"os"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/server"
)

// Two switches about the runner's part in a PR (both off by default: the runner then merges every PR as before and
// results.json is unchanged).
//
//	ZOO_NO_MERGE=on          the runner does not play the reviewer: a PR stays open (its body and diff are still kept
//	                         under prs/), pr-open ends the incident's part of the run, and the result records pr_opened
//	                         and merged apart (merged: false). Without it "resolved" measures the platform and the
//	                         runner's merge together.
//	ZOO_MARK_GATE_BYPASS=on  a run whose remedy log shows the accuracy gate bypassed (gate.lab_bypass) is marked
//	                         (gate_bypassed, a note, the PR cell of the summary): under a production configuration that
//	                         step stops at a report. Record only: nothing the platform or the runner does changes.

// noMergeOn: ZOO_NO_MERGE=on.
func noMergeOn() bool { return strings.TrimSpace(os.Getenv("ZOO_NO_MERGE")) == "on" }

// markGateBypassOn: ZOO_MARK_GATE_BYPASS=on.
func markGateBypassOn() bool { return strings.TrimSpace(os.Getenv("ZOO_MARK_GATE_BYPASS")) == "on" }

// gateBypassLines: what the lab bypass logs every time it turns a gate's report-only answer into a PR (the root fix's
// accuracy gate, the mitigation track's gate).
var gateBypassLines = []string{server.LogGateBypassed, server.LogMitigationGateBypassed}

// gateBypassed: the remedy log of the run shows the accuracy gate bypassed at least once.
func gateBypassed(remedyLog string) bool {
	b, err := os.ReadFile(remedyLog)
	if err != nil {
		return false
	}
	for _, l := range gateBypassLines {
		if strings.Contains(string(b), l) {
			return true
		}
	}
	return false
}

// shouldMerge: whether the runner merges a PR it sees open (not with ZOO_NO_MERGE=on).
func shouldMerge(noMerge bool) bool { return !noMerge }

// runTerminal: terminal, and with ZOO_NO_MERGE=on an open PR is the end of the incident's part too (nobody merges it).
func runTerminal(state string, healPending, noMerge bool) bool {
	return terminal(state, healPending) || (noMerge && state == server.StatePROpen)
}

// mergedField: Result.Merged — nil with ZOO_NO_MERGE off (results.json as before), else whether the incident was
// ever merged (seen: its states, as IncidentResult.Seen).
func mergedField(noMerge bool, seen map[string]float64) *bool {
	if !noMerge {
		return nil
	}
	_, m := seen[server.StateMerged]
	return &m
}
