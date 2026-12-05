package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
)

// ai.runs_dir: every run is kept as JSON with its transcript; without it nothing is written.
func TestKeepAIRuns(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runs")
	f := &AIFallback{RunsDir: dir}
	run := &ai.Run{Transcript: []ai.Turn{{}}, Queries: 3}
	f.keep(contract.Symptom{ID: "a/b c"}, run, time.Date(2026, 12, 5, 4, 0, 0, 0, time.UTC))
	fs, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(fs) != 1 || filepath.Base(fs[0]) != "a_b_c-20261205T040000.000.json" {
		t.Fatalf("%v", fs)
	}
	b, _ := os.ReadFile(fs[0])
	var back ai.Run
	if json.Unmarshal(b, &back) != nil || back.Queries != 3 || len(back.Transcript) != 1 {
		t.Fatalf("%s", b)
	}
	(&AIFallback{}).keep(contract.Symptom{ID: "x"}, run, time.Now()) // off: no panic, nothing written
}
