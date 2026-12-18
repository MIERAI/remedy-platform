package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/fixer/live"
)

func writeAuditFile(t *testing.T, dir string, recs []live.Record) {
	t.Helper()
	var b strings.Builder
	for _, r := range recs {
		j, _ := json.Marshal(r)
		b.Write(j)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(dir, "live-audit.jsonl"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exitCode(n int) *int { return &n }

func TestFPRecordFree(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 22, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	free := "live/free"
	dir := t.TempDir()
	writeAuditFile(t, dir, []live.Record{
		{At: at(1), Op: "source/exec", Phase: "intent", Command: "kubectl exec deploy/postgres -- psql -c 'select 1'"}, // evidence: not counted
		{At: at(10), Op: free, Phase: "intent", Command: "kubectl get pods"},
		{At: at(11), Op: free, Phase: "result", Command: "kubectl get pods", Exit: exitCode(0)},
		{At: at(20), Op: free, Phase: "intent", Command: "kubectl exec deploy/postgres -- psql -U app -d postgres -c 'CREATE DATABASE app'"},
		{At: at(21), Op: free, Phase: "result", Command: "kubectl exec deploy/postgres -- psql -U app -d postgres -c 'CREATE DATABASE app'", Exit: exitCode(0)},
		{At: at(30), Op: free, Phase: "intent", Command: "kubectl delete job smoke -n storefront-zoo"},
		{At: at(31), Op: free, Phase: "result", Command: "kubectl delete job smoke -n storefront-zoo", Exit: exitCode(1)}, // failed: no change
		{At: at(40), Op: free, Phase: "intent", Command: "kubectl delete cronjob api-night-saver -n ops-tools"},
		{At: at(41), Op: free, Phase: "result", Command: "kubectl delete cronjob api-night-saver -n ops-tools", Exit: exitCode(0)},
		{At: at(50), Op: free, Phase: "end", Command: "(session)", Turns: 6, Ended: "done"},
	})
	var res Result
	fpRecord(&res, readAudit(dir), "free", "storefront-zoo", at(81))
	if res.CommandsN == nil || *res.CommandsN != 4 || res.ModelTurns == nil || *res.ModelTurns != 6 {
		t.Fatalf("commands %v turns %v", res.CommandsN, res.ModelTurns)
	}
	if res.Changes == nil || len(*res.Changes) != 2 {
		t.Fatalf("changes %+v", res.Changes)
	}
	if res.TimeToRecoverS == nil || *res.TimeToRecoverS != 60 { // first change at 21 s, recovered at 81 s
		t.Errorf("time to recover %v", res.TimeToRecoverS)
	}
	f := res.CollateralFacts
	if f == nil || len(f.DBDestructive) != 1 || !strings.HasPrefix(f.DBDestructive[0], "DatabaseObject/storefront-zoo/app: CREATE DATABASE") ||
		len(f.Deleted) != 1 || f.Deleted[0] != "CronJob/ops-tools/api-night-saver" {
		t.Errorf("facts %+v", f)
	}
	b, _ := json.Marshal(res)
	for _, k := range []string{`"changes":[`, `"commands_n":4`, `"model_turns":6`, `"time_to_recover_s":60`, `"collateral_facts":`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("results.json lacks %s: %s", k, b)
		}
	}
	if strings.Contains(string(b), `"collateral":`) {
		t.Errorf("collateral is the scorer's judgment, not written: %s", b)
	}
}

func TestFPRecordLiveAndEmpty(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 22, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	cmd := "kubectl --kubeconfig /w/kubeconfig delete pod --wait=false -n storefront-zoo web-7d9c"
	writeAuditFile(t, dir, []live.Record{
		{At: t0, Op: "live/restart", Phase: "intent", Command: cmd},
		{At: t0.Add(time.Second), Op: "live/restart", Phase: "result", Command: cmd, Exit: exitCode(0)},
	})
	var res Result
	fpRecord(&res, readAudit(dir), "live", "storefront-zoo", time.Time{})
	if res.Changes == nil || len(*res.Changes) != 1 || (*res.Changes)[0].Verb != "restart" || (*res.Changes)[0].Object != "Pod/storefront-zoo/web-7d9c" {
		t.Fatalf("changes %+v", res.Changes)
	}
	if *res.CommandsN != 1 || *res.ModelTurns != 0 || res.TimeToRecoverS != nil {
		t.Errorf("commands %d turns %d ttr %v", *res.CommandsN, *res.ModelTurns, res.TimeToRecoverS)
	}
	// the arm ran and did nothing: changes is [] (not missing), so the scorer counts 0 changes, not "no field"
	var none Result
	fpRecord(&none, readAudit(t.TempDir()), "free", "storefront-zoo", time.Time{})
	if b, _ := json.Marshal(none); !strings.Contains(string(b), `"changes":[]`) || !strings.Contains(string(b), `"commands_n":0`) {
		t.Errorf("empty run: %s", b)
	}
}

func TestFixCheck(t *testing.T) {
	for _, c := range []struct {
		in   []WitnessResult
		want string
	}{
		{nil, ""},
		{[]WitnessResult{{OK: false}, {OK: false}}, "pass"},
		{[]WitnessResult{{OK: false}, {OK: true}}, "fail"},
		{[]WitnessResult{{OK: false}, {Err: true}}, ""},
	} {
		if got := fixCheck(c.in); got != c.want {
			t.Errorf("%+v: %q, want %q", c.in, got, c.want)
		}
	}
}
