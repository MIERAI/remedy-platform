package ledger

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/gate"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// plainForge hides the localgit admin helpers: a forge the CLI may not merge on (like GitHub).
type plainForge struct{ port.Forge }

func TestIncidentOf(t *testing.T) {
	for b, want := range map[string]string{
		"remedy/ledger-inc-20261201-abc123-report-only": "inc-20261201-abc123",
		"remedy/ledger-inc-1-not-effective":             "inc-1",
		"remedy/ledger-inc-1-resolved":                  "inc-1",
		"remedy/ledger-inc-1-regressed":                 "inc-1",
		"remedy/ledger-inc-1-weird":                     "",
	} {
		if got := incidentOf(b); got != want {
			t.Errorf("%s: %q, want %q", b, got, want)
		}
	}
}

func TestLabel(t *testing.T) {
	ctx := context.Background()
	repo := dataRepo(t)
	fg := localgit.New()
	l := New(fg, repo)
	t1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rec := func(o contract.Outcome) port.PR {
		pr, err := l.RecordOutcome(ctx, o, nil)
		if err != nil {
			t.Fatal(err)
		}
		return pr
	}
	rec(outcome("inc-a", "hotspot", "ai", contract.OutcomeReportOnly, t1))
	rec(outcome("inc-b", "hotspot", "ai", contract.OutcomeReportOnly, t1.Add(time.Hour)))
	prC := rec(outcome("inc-c", "load", "rule", contract.OutcomeReportOnly, t1.Add(2*time.Hour)))
	prD := rec(outcome("inc-d", "load", "rule", contract.OutcomeReportOnly, t1.Add(3*time.Hour)))
	if err := fg.Merge(ctx, repo, prC.ID); err != nil { // merged by hand, no label yet
		t.Fatal(err)
	}
	if err := fg.Close(ctx, repo, prD.ID, "记录不对"); err != nil { // a closed ledger PR is left out
		t.Fatal(err)
	}

	es, err := l.Entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range es {
		got = append(got, e.Outcome.Incident+":"+map[bool]string{true: "main", false: "pr"}[e.Merged()])
		if !e.Pending() {
			t.Errorf("%s not pending", e.Outcome.Incident)
		}
	}
	if strings.Join(got, ",") != "inc-c:main,inc-b:pr,inc-a:pr" {
		t.Fatalf("entries = %v", got)
	}

	// Unknown incident / bad label.
	if _, err := l.Label(ctx, "inc-zzz", LabelInput{Human: HumanCorrect}); err == nil {
		t.Fatal("unknown incident labeled")
	}
	if _, err := l.Label(ctx, "inc-a", LabelInput{Human: "yes"}); err == nil {
		t.Fatal("bad label accepted")
	}
	if _, err := l.Label(ctx, "inc-a", LabelInput{Human: HumanCorrect, Actual: "load"}); err == nil {
		t.Fatal("correct with a different actual category accepted")
	}

	// A forge without admin helpers: stop, never merge.
	pl := New(plainForge{fg}, repo)
	if _, err := pl.Label(ctx, "inc-a", LabelInput{Human: HumanCorrect}); !errors.Is(err, ErrNeedsMerge) {
		t.Fatalf("plain forge: %v", err)
	}

	// Unmerged → edited on the branch and merged.
	res, err := l.Label(ctx, "inc-a", LabelInput{Human: HumanCorrect, Note: "看过报告,对"})
	if err != nil || !res.Merged || !res.Changed {
		t.Fatalf("label inc-a: %+v %v", res, err)
	}
	if pr, _ := fg.Get(ctx, repo, Branch(outcome("inc-a", "", "", contract.OutcomeReportOnly, t1))); pr.State != "merged" {
		t.Fatalf("inc-a PR %s", pr.State)
	}
	// Idempotent.
	res, err = l.Label(ctx, "inc-a", LabelInput{Human: HumanCorrect})
	if err != nil || res.Changed || res.Merged {
		t.Fatalf("again: %+v %v", res, err)
	}
	// Merged without a label → committed on the default branch.
	res, err = l.Label(ctx, "inc-c", LabelInput{Human: HumanIncorrect, Actual: "hotspot"})
	if err != nil || res.Merged || !res.Changed {
		t.Fatalf("label inc-c: %+v %v", res, err)
	}
	// Relabel.
	if _, err := l.Label(ctx, "inc-b", LabelInput{Human: HumanUnknown}); err != nil {
		t.Fatal(err)
	}

	outs, err := l.Outcomes(ctx, "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]contract.Outcome{}
	for _, o := range outs {
		by[o.Incident] = o
	}
	if o := by["inc-a"]; o.Human != HumanCorrect || o.HumanNote != "看过报告,对" || o.Note != "" {
		t.Errorf("inc-a = %+v", o)
	}
	if o := by["inc-c"]; o.Human != HumanIncorrect || o.Actual != "hotspot" {
		t.Errorf("inc-c = %+v", o)
	}
	if o := by["inc-b"]; o.Human != HumanUnknown {
		t.Errorf("inc-b = %+v", o)
	}
	if _, ok := by["inc-d"]; ok {
		t.Error("closed inc-d on main")
	}
	// The gate now has samples: inc-a (correct, ai, hotspot/L2).
	if s := gate.Compute([]contract.Outcome{by["inc-a"], by["inc-b"]}, contract.L2Spec, 30); s.Samples != 1 || s.Correct != 1 {
		t.Errorf("gate stats %+v", s)
	}
	es, _ = l.Entries(ctx)
	pending := 0
	for _, e := range es {
		if e.Pending() {
			pending++
		}
	}
	if pending != 1 { // inc-b (unknown)
		t.Errorf("pending = %d", pending)
	}
}
