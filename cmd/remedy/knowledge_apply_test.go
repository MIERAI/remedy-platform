package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/learn"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return string(out)
}

// applyRepo: a data repository with a learned shadow rule (rules/learned-auth.yaml) and, per verdict, an outcome whose
// verified cause the shadow entry got right (true) or wrong (false), one minute apart, oldest first.
func applyRepo(t *testing.T, verdicts ...bool) string {
	t.Helper()
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(dir, "data")
	raw, err := os.ReadFile("../../rules/auth-failure-manual.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s := strings.ReplaceAll(string(raw), "auth-failure-manual", "learned-auth")
	s = strings.Replace(s, "status: active", "status: shadow", 1)
	s = strings.Replace(s, "provenance: {by: human}", "provenance: {by: model, ref: m, incidents: [inc-a, inc-b]}", 1)
	if err := os.MkdirAll(filepath.Join(repo, "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "rules", "learned-auth.yaml"), []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	for i, right := range verdicts {
		cat := "auth_credential_failure"
		if !right {
			cat = "config_drift"
		}
		o := contract.Outcome{Schema: contract.SchemaOutcome, Incident: "inc-" + string(rune('c'+i)), By: "ai", Category: cat,
			State: contract.OutcomeResolved, Verified: []string{contract.VerifiedSymptom, contract.VerifiedCause},
			Cure: contract.CureCauseRemoved, At: at.Add(time.Duration(i) * time.Minute),
			Shadow: []contract.Shadow{{Entry: "learned-auth@1", Category: "auth_credential_failure"}}}
		if _, err := (learn.DirLedger{Dir: repo}).RecordOutcome(context.Background(), o, nil); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, repo, "init", "-q", "-b", "main")
	gitIn(t, repo, "add", "rules", "outcomes")
	gitIn(t, repo, "commit", "-qm", "init")
	return repo
}

func TestKnowledgeApplyDryRunThenPR(t *testing.T) {
	repo := applyRepo(t, true, true, true)
	before, _ := os.ReadFile(filepath.Join(repo, "rules", "learned-auth.yaml"))
	args := []string{"apply", "--ledger", repo, "--rules", filepath.Join(repo, "rules")}

	var b bytes.Buffer
	if err := runKnowledge(&b, args); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"dry run: nothing written", "learned-auth@1  shadow → active  [planned]",
		"3 consecutive correct shadow verdicts (≥ 3", "file rules/learned-auth.yaml, branch knowledge-status/learned-auth-v1-active"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(gitIn(t, repo, "branch", "--list"), "knowledge-status") {
		t.Fatal("dry run created a branch")
	}

	b.Reset()
	if err := runKnowledge(&b, append(args, "--pr", "--json")); err != nil {
		t.Fatal(err)
	}
	var rs []applyResult
	if err := json.Unmarshal(b.Bytes(), &rs); err != nil {
		t.Fatalf("%v\n%s", err, b.String())
	}
	if len(rs) != 1 || rs[0].State != "opened" || rs[0].PR != "knowledge-status/learned-auth-v1-active" || rs[0].To != "active" {
		t.Fatalf("%+v", rs)
	}
	// The default branch is untouched (never merged); the PR branch carries the new status and a history line.
	if after, _ := os.ReadFile(filepath.Join(repo, "rules", "learned-auth.yaml")); !bytes.Equal(before, after) {
		t.Error("the working tree changed")
	}
	if got := gitIn(t, repo, "show", "main:rules/learned-auth.yaml"); got != string(before) {
		t.Error("main changed")
	}
	onBranch := gitIn(t, repo, "show", "knowledge-status/learned-auth-v1-active:rules/learned-auth.yaml")
	rs2, err := rule.Parse([]byte(onBranch), "x.yaml")
	if err != nil {
		t.Fatal(err)
	}
	env := rs2[0].Knowledge
	if env.Status != "active" || len(env.History) != 1 || env.History[0].To != "active" ||
		env.History[0].PR != "knowledge-status/learned-auth-v1-active" || !strings.Contains(env.History[0].Why, "shadow → active") {
		t.Errorf("%+v", env)
	}
	// The rule body is kept line for line.
	if !strings.Contains(onBranch, strings.SplitN(string(before), "schema: rule/v1", 2)[1]) {
		t.Error("the rule body changed")
	}

	// Again: the open PR is not opened twice.
	b.Reset()
	if err := runKnowledge(&b, append(args, "--pr")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "skipped: a status PR is already open") {
		t.Error(b.String())
	}
}

func TestKnowledgeApplyNothingAndSkips(t *testing.T) {
	// Two right verdicts: still shadow, nothing planned.
	repo := applyRepo(t, true, true)
	var b bytes.Buffer
	if err := runKnowledge(&b, []string{"apply", "--ledger", repo, "--rules", filepath.Join(repo, "rules"), "--pr"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "no entry's policy status differs") {
		t.Error(b.String())
	}

	// Two wrong of the last verdicts: demoted. --only another id: nothing.
	repo = applyRepo(t, false, true, false)
	b.Reset()
	if err := runKnowledge(&b, []string{"apply", "--ledger", repo, "--rules", filepath.Join(repo, "rules"), "--only", "other"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "no entry's policy status differs") {
		t.Error(b.String())
	}
	b.Reset()
	if err := runKnowledge(&b, []string{"apply", "--ledger", repo, "--rules", filepath.Join(repo, "rules")}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "learned-auth@1  shadow → demoted  [planned]") || !strings.Contains(b.String(), "2 wrong of the last 3") {
		t.Error(b.String())
	}

	// A product entry whose policy status differs (statistics from outcomes, file not in the data repository): skipped.
	dir := t.TempDir()
	writeStatsOutcomes(t, dir)
	b.Reset()
	if err := runKnowledge(&b, []string{"apply", "--dir", dir, "--repo", repo, "--rules", "../../rules", "--pr"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "drift-resync@1  active → shadow  [skipped]") || !strings.Contains(b.String(), "no rules/ file of the data repository") {
		t.Error(b.String())
	}

	// --pr without a repository is refused.
	if err := runKnowledge(&b, []string{"apply", "--dir", dir, "--rules", "../../rules", "--pr"}); err == nil {
		t.Error("--pr without a repository accepted")
	}
}
