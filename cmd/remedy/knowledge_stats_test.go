package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/knowledge"
	"github.com/MIERAI/remedy-platform/internal/learn"
)

var statsClock = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

// writeStatsOutcomes: a cure, a rollout-only resolution and a failure of drift-resync@1, and one outcome from before
// contract 1.3, in a ledger directory.
func writeStatsOutcomes(t *testing.T, dir string) {
	t.Helper()
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	outs := []contract.Outcome{
		{Incident: "inc-1", By: "rule", Entry: "drift-resync@1", Category: "config_drift", State: contract.OutcomeResolved,
			Verified: []string{contract.VerifiedSymptom, contract.VerifiedCause}, Cure: contract.CureCauseRemoved, At: at},
		{Incident: "inc-2", By: "rule", Entry: "drift-resync@1", Category: "config_drift", State: contract.OutcomeResolved,
			Verified: []string{contract.VerifiedSymptom}, Cure: contract.CureRollout, At: at.Add(time.Hour)},
		{Incident: "inc-3", By: "rule", Entry: "drift-resync@1", Category: "config_drift", State: contract.OutcomeNotEffective, At: at.Add(2 * time.Hour)},
		{Incident: "inc-4", By: "rule", Category: "config_drift", State: contract.OutcomeResolved,
			Verified: []string{contract.VerifiedCause}, Cure: contract.CureCauseRemoved, At: at.Add(-24 * time.Hour)},
	}
	for _, o := range outs {
		o.Schema = contract.SchemaOutcome
		if _, err := (learn.DirLedger{Dir: dir}).RecordOutcome(context.Background(), o, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestKnowledgeStatsDir(t *testing.T) {
	dir := t.TempDir()
	writeStatsOutcomes(t, dir)
	var b bytes.Buffer
	if err := runKnowledge(&b, []string{"stats", "--dir", dir, "--rules", "../../rules"}); err != nil {
		t.Fatal(err)
	}
	s := b.String()
	for _, want := range []string{
		"4 outcomes (3 with an entry, 1 without, 0 mitigation track and 0 shared diagnoses not counted)",
		"KIND       ENTRY", "HITS  VERIFIED  CURES  ROLLOUT  FAILS  LAST  SHADOW  STREAK  RULE",
		"rule       drift-resync@1",
		"checklist  lookalike:image-pull@1",
		"unattributed (no entry",
		"rule  config_drift",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("no %q in\n%s", want, s)
		}
	}
	line := ""
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, "rule       drift-resync@1 ") {
			line = strings.Join(strings.Fields(l), " ")
		}
	}
	// 3 hits, 3 verifications, 1 cure (the rollout one does not count), 1 rollout-only, 1 failure, 1/3, no shadow verdicts → shadow
	if line != "rule drift-resync@1 active 3 3 1 1 1 1/3 0/0 0 shadow" {
		t.Errorf("drift-resync row %q", line)
	}
}

func TestKnowledgeStatsJSONFromLedgerRepo(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(dir, "data")
	writeStatsOutcomes(t, repo)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "outcomes"}, {"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	var b bytes.Buffer
	if err := runKnowledgeStats(&b, []string{"--ledger", repo, "--rules", "../../rules", "--json"}, statsClock); err != nil {
		t.Fatal(err)
	}
	var r knowledge.StatsReport
	if err := json.Unmarshal(b.Bytes(), &r); err != nil {
		t.Fatalf("%v\n%s", err, b.String())
	}
	if r.Schema != knowledge.StatsSchema || !r.At.Equal(statsClock) || r.Totals.Outcomes != 4 || len(r.Unattributed) != 1 {
		t.Fatalf("%+v", r)
	}
	var drift knowledge.EntryStats
	zero := 0
	for _, e := range r.Entries {
		if e.Ref == "drift-resync@1" {
			drift = e
		} else if e.Hits == 0 {
			zero++
		}
	}
	if drift.Hits != 3 || drift.VerifiedCures != 1 || drift.RolloutOnly != 1 || drift.Failures != 1 || drift.RuleStatus != knowledge.StatusShadow {
		t.Errorf("%+v", drift)
	}
	if zero != len(r.Entries)-1 || zero < 20 {
		t.Errorf("zero-hit entries %d of %d", zero, len(r.Entries))
	}
	if u := r.Unattributed[0]; u.By != "rule" || u.Category != "config_drift" || u.VerifiedCures != 1 || len(u.Candidates) == 0 {
		t.Errorf("%+v", u)
	}
}

func TestKnowledgeStatsUsage(t *testing.T) {
	var b bytes.Buffer
	if err := runKnowledge(&b, []string{"stats", "--dir", "a", "--ledger", "b", "--rules", "../../rules"}); err == nil {
		t.Error("--dir and --ledger together accepted")
	}
}
