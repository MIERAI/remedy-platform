package ledger

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
)

// dataRepo: a temp repo shaped like a data repo (design §7.2).
func dataRepo(t *testing.T) string {
	t.Helper()
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	for _, f := range []string{"outcomes/.keep", "cases/.keep", "rules/.keep"} {
		os.MkdirAll(filepath.Join(dir, filepath.Dir(f)), 0o755)
		os.WriteFile(filepath.Join(dir, f), nil, 0o644)
	}
	os.WriteFile(filepath.Join(dir, "README.md"), []byte("# data\n"), 0o644)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	return dir
}

func outcome(inc, cat, by, state string, at time.Time) contract.Outcome {
	return contract.Outcome{Incident: inc, Proposal: cat + "/x/0000", Category: cat, Layer: contract.L2Spec, By: by, State: state, At: at}
}

func TestRecordAndRead(t *testing.T) {
	ctx := context.Background()
	repo := dataRepo(t)
	fg := localgit.New()
	l := New(fg, repo)
	t1 := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	c := &contract.Case{ID: "case-hot-1", Symptom: contract.Symptom{Kind: "latency-burn"}, Expect: contract.CaseExpect{Rule: "hotspot-row-lock"}}
	pr, err := l.RecordOutcome(ctx, outcome("inc-1", "hotspot", "rule", contract.OutcomeResolved, t1), c)
	if err != nil {
		t.Fatal(err)
	}
	if pr.State != "open" || !strings.HasPrefix(pr.Branch, "remedy/ledger-inc-1-resolved") {
		t.Fatalf("pr = %+v", pr)
	}
	// Recording again while open: the same PR.
	again, err := l.RecordOutcome(ctx, outcome("inc-1", "hotspot", "rule", contract.OutcomeResolved, t1), c)
	if err != nil || again.ID != pr.ID {
		t.Fatalf("again = %+v, %v", again, err)
	}
	// Not merged yet → not visible.
	if got, err := l.Outcomes(ctx, "", "", 0); err != nil || len(got) != 0 {
		t.Fatalf("before merge: %v %v", got, err)
	}
	m, _ := fg.Show(ctx, repo, pr.ID)
	if !strings.Contains(m.Body, "outcomes/2026/inc-1.json") || !strings.Contains(m.Body, "cases/hotspot/case-hot-1.json") {
		t.Fatalf("body = %s", m.Body)
	}
	if err := fg.Merge(ctx, repo, pr.ID); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"outcomes/2026/inc-1.json", "cases/hotspot/case-hot-1.json"} {
		if _, err := os.Stat(filepath.Join(repo, f)); err != nil {
			t.Fatalf("%s not merged: %v", f, err)
		}
	}

	// More outcomes, merged.
	for _, o := range []contract.Outcome{
		outcome("inc-2", "hotspot", "ai", contract.OutcomeNotEffective, t1.Add(time.Hour)),
		outcome("inc-3", "load", "rule", contract.OutcomeResolved, t1.Add(2*time.Hour)),
		outcome("inc-4", "hotspot", "rule", contract.OutcomeRejected, time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)),
	} {
		pr, err := l.RecordOutcome(ctx, o, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := fg.Merge(ctx, repo, pr.ID); err != nil {
			t.Fatal(err)
		}
	}
	all, err := l.Outcomes(ctx, "", "", 0)
	if err != nil || len(all) != 4 || all[0].Incident != "inc-4" || all[3].Incident != "inc-1" {
		t.Fatalf("all = %+v, %v", all, err)
	}
	hot, _ := l.Outcomes(ctx, "hotspot", "rule", 0)
	if len(hot) != 2 || hot[0].Incident != "inc-4" || hot[1].Incident != "inc-1" {
		t.Fatalf("hotspot/rule = %+v", hot)
	}
	one, _ := l.Outcomes(ctx, "", "", 1)
	if len(one) != 1 || one[0].Incident != "inc-4" || one[0].Schema != contract.SchemaOutcome {
		t.Fatalf("limit 1 = %+v", one)
	}
}

func TestRejectsUnsafeNames(t *testing.T) {
	l := New(localgit.New(), dataRepo(t))
	for _, o := range []contract.Outcome{
		{Incident: "../evil", State: "resolved"},
		{Incident: "inc", State: ""},
		{Incident: "a/b", State: "resolved"},
	} {
		if _, err := l.RecordOutcome(context.Background(), o, nil); err == nil {
			t.Errorf("%+v accepted", o)
		}
	}
	if _, err := l.RecordOutcome(context.Background(), contract.Outcome{Incident: "inc", State: "resolved"}, &contract.Case{ID: "../x"}); err == nil {
		t.Error("unsafe case id accepted")
	}
}
