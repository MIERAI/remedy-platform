package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/server"
)

var allStates = []string{server.StateResolved, server.StateReportOnly, server.StateRejected, server.StateNoFix, server.StatePROpen,
	server.StateMerged, "verifying", "diagnosing", "diagnosed", "proposed", "not-effective", "mitigated"}

// ZOO_NO_MERGE off: the runner merges and an open PR is not the end, exactly as before.
func TestNoMergeOffUnchanged(t *testing.T) {
	if !shouldMerge(false) {
		t.Fatal("off: the runner merges")
	}
	for _, st := range allStates {
		for _, heal := range []bool{false, true} {
			if runTerminal(st, heal, false) != terminal(st, heal) {
				t.Errorf("off: %s/%v differs from terminal", st, heal)
			}
		}
	}
	if mergedField(false, map[string]float64{server.StateMerged: 1}) != nil {
		t.Error("off: no merged field")
	}
	// results.json of a run with the switches off has no new keys
	b, _ := json.Marshal(Result{ID: "x", PROpened: true})
	for _, k := range []string{`"merged"`, `"gate_bypassed"`} {
		if strings.Contains(string(b), k) {
			t.Errorf("off: %s in %s", k, b)
		}
	}
}

func TestNoMergeOn(t *testing.T) {
	if shouldMerge(true) {
		t.Fatal("on: the runner does not merge")
	}
	if !runTerminal(server.StatePROpen, false, true) {
		t.Error("on: an open PR ends the incident's part")
	}
	for _, st := range allStates {
		if st != server.StatePROpen && runTerminal(st, false, true) != terminal(st, false) {
			t.Errorf("on: %s changed", st)
		}
	}
	if m := mergedField(true, map[string]float64{server.StatePROpen: 3}); m == nil || *m {
		t.Errorf("on, open: %v", m)
	}
	if m := mergedField(true, map[string]float64{server.StatePROpen: 3, server.StateMerged: 9}); m == nil || !*m {
		t.Errorf("on, merged: %v", m)
	}
	f := false
	if c := pr(Result{PROpened: true, Merged: &f}); !strings.Contains(c, "✅") || c == pr(Result{PROpened: true}) {
		t.Errorf("summary cell: %q", c)
	}
}

func TestGateBypassMark(t *testing.T) {
	dir := t.TempDir()
	with, without := filepath.Join(dir, "a.log"), filepath.Join(dir, "b.log")
	_ = os.WriteFile(with, []byte(`time=... level=WARN msg="LAB ONLY: accuracy gate bypassed" category=x`+"\n"), 0o644)
	_ = os.WriteFile(without, []byte("level=INFO msg=pass\n"), 0o644)
	if !gateBypassed(with) || gateBypassed(without) || gateBypassed(filepath.Join(dir, "none.log")) {
		t.Fatal("gateBypassed")
	}
	if c := pr(Result{PROpened: true, GateBypassed: true}); c == pr(Result{PROpened: true}) || !strings.Contains(c, "lab_bypass") {
		t.Errorf("summary cell: %q", c)
	}
}
