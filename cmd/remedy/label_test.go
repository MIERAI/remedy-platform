package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/ledger"
)

func TestParseLabelArgs(t *testing.T) {
	a, err := parseLabelArgs([]string{"inc-1", "--config", "x.yaml", "incorrect", "--note=看过", "--actual", "load", "--all"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(a.pos, ",") != "inc-1,incorrect" || a.config != "x.yaml" || a.note != "看过" || a.actual != "load" || !a.all {
		t.Fatalf("%+v", a)
	}
	for _, bad := range [][]string{{"--note"}, {"--bogus", "x"}, {"--all=1"}} {
		if _, err := parseLabelArgs(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestLabelCommand(t *testing.T) {
	ctx := context.Background()
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(dir, "data")
	os.MkdirAll(filepath.Join(repo, "outcomes"), 0o755)
	os.WriteFile(filepath.Join(repo, "outcomes", ".keep"), nil, 0o644)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	l := ledger.New(localgit.New(), repo)
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	for i, inc := range []string{"inc-20261201-aaaaaa", "inc-20261201-bbbbbb"} {
		o := contract.Outcome{Incident: inc, Category: "cpu-saturation", Layer: contract.L1Config, By: "ai",
			State: contract.OutcomeReportOnly, Note: "report-only 模式", At: at.Add(time.Duration(i) * time.Hour)}
		if _, err := l.RecordOutcome(ctx, o, nil); err != nil {
			t.Fatal(err)
		}
	}
	reports := filepath.Join(dir, "reports")
	os.MkdirAll(filepath.Join(reports, "2026-12-01"), 0o755)
	os.WriteFile(filepath.Join(reports, "2026-12-01", "inc-20261201-aaaaaa.md"), []byte("# 报告\n"), 0o644)
	cfg := filepath.Join(dir, "remedy.yaml")
	os.WriteFile(cfg, []byte("mode: report-only\nreports: reports\nledger:\n  repo: data\n"), 0o644)

	run := func(args ...string) (string, error) {
		var b bytes.Buffer
		err := runLabel(ctx, &b, append(args, "--config", cfg))
		return b.String(), err
	}
	out, err := run("list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "inc-20261201-aaaaaa  2026-12-01 03:00Z  cpu-saturation/L1  ai  report-only  human=-  未合并:remedy/ledger-inc-20261201-aaaaaa-report-only  报告="+filepath.Join(reports, "2026-12-01", "inc-20261201-aaaaaa.md")) ||
		!strings.Contains(out, "共 2 条待标注") {
		t.Fatalf("list:\n%s", out)
	}
	if _, err := run("set", "inc-nope", "correct"); err == nil {
		t.Fatal("unknown incident accepted")
	}
	out, err = run("set", "inc-20261201-aaaaaa", "incorrect", "--note", "其实是流量高峰", "--actual", "traffic-spike")
	if err != nil || !strings.Contains(out, "并合并了经验库分支") {
		t.Fatalf("set: %s %v", out, err)
	}
	out, err = run("set", "inc-20261201-aaaaaa", "incorrect")
	if err != nil || !strings.Contains(out, "没有改动") {
		t.Fatalf("set again: %s %v", out, err)
	}
	out, err = run("show", "inc-20261201-aaaaaa")
	if err != nil || !strings.Contains(out, `"human": "incorrect"`) || !strings.Contains(out, `"actual": "traffic-spike"`) ||
		!strings.Contains(out, "(默认分支)") || !strings.Contains(out, "报告: "+reports) {
		t.Fatalf("show: %s %v", out, err)
	}
	out, _ = run("list")
	if strings.Contains(out, "aaaaaa") || !strings.Contains(out, "共 1 条待标注") {
		t.Fatalf("list after:\n%s", out)
	}
	out, _ = run("list", "--all")
	if !strings.Contains(out, "aaaaaa") || !strings.Contains(out, "human=incorrect  main") {
		t.Fatalf("list --all:\n%s", out)
	}
	// The gate reads it now.
	got, err := l.Outcomes(ctx, "cpu-saturation", "ai", 0)
	if err != nil || len(got) != 1 || got[0].Human != "incorrect" {
		t.Fatalf("outcomes %v %v", got, err)
	}
	// The main worktree of the ledger stays clean.
	if st, _ := exec.Command("git", "-C", repo, "status", "--porcelain").Output(); len(st) != 0 {
		t.Fatalf("ledger worktree dirty: %s", st)
	}
}
