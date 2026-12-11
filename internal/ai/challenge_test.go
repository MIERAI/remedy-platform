package ai

import (
	"context"
	"strings"
	"testing"
)

// reviewer replies are recognised by the reviewer's system text inside the prompt (the fake model has one Complete).
func twoRoleModel(diag []string, review []string) *fakeModel {
	di, ri := 0, 0
	return &fakeModel{script: func(_ int, p string) string {
		if strings.Contains(p, "independent reviewer of a fault diagnosis") {
			if ri >= len(review) {
				return `{"status":"confirmed","reason":"ok"}`
			}
			ri++
			return review[ri-1]
		}
		if di >= len(diag) {
			return `{"action":"give_up","reason":"script ended"}`
		}
		di++
		return diag[di-1]
	}}
}

const notConfirmed = `{"status":"insufficient","reason":"no blocker was shown","missing":["who holds the lock"]}`

func TestChallengeConfirmedNoChange(t *testing.T) {
	m := twoRoleModel([]string{queryHeap, concludeLeak}, []string{`{"status":"confirmed","reason":"all claims backed"}`})
	d, s := newDiag(t, "INC-1999.json", m)
	d.Challenge = ChallengeRevise
	r, err := d.Run(context.Background(), s)
	if err != nil || r.Diagnosis.Conclusion == nil || r.Diagnosis.ReportOnly {
		t.Fatalf("%v %+v", err, r.Diagnosis)
	}
	if len(r.Challenges) != 1 || r.Challenges[0].Status != "confirmed" {
		t.Errorf("verdict recorded: %+v", r.Challenges)
	}
}

func TestChallengeReviseSendsItBackOnceAndTheFinalStands(t *testing.T) {
	m := twoRoleModel([]string{queryHeap, concludeLeak, concludeLeak}, []string{notConfirmed, notConfirmed})
	d, s := newDiag(t, "INC-1999.json", m)
	d.Challenge = ChallengeRevise
	r, err := d.Run(context.Background(), s)
	if err != nil || r.Diagnosis.Conclusion == nil {
		t.Fatalf("%v %+v", err, r.Diagnosis)
	}
	if len(r.Challenges) != 2 {
		t.Fatalf("reviewed twice (the second time the budget of one send-back is used up): %+v", r.Challenges)
	}
	if r.Diagnosis.ReportOnly {
		t.Error("revise mode never blocks")
	}
	fed := false
	for _, p := range m.prompts {
		if strings.Contains(p, "did not confirm your conclusion (insufficient): no blocker was shown") && strings.Contains(p, "who holds the lock") {
			fed = true
		}
	}
	if !fed {
		t.Error("the diagnoser must be told the reason and what is missing")
	}
}

func TestChallengeBlockMakesItReportOnlyAndKeepsTheConclusion(t *testing.T) {
	m := twoRoleModel([]string{queryHeap, concludeLeak, concludeLeak}, []string{notConfirmed, notConfirmed})
	d, s := newDiag(t, "INC-1999.json", m)
	d.Challenge = ChallengeBlock
	r, _ := d.Run(context.Background(), s)
	dg := r.Diagnosis
	if !dg.ReportOnly || dg.Conclusion == nil || dg.Conclusion.Category != "memory_leak" {
		t.Fatalf("report-only with the conclusion written out: %+v", dg)
	}
	if !strings.Contains(dg.Reason, "reviewer did not confirm (insufficient)") {
		t.Errorf("reason: %q", dg.Reason)
	}
}

func TestChallengeErrorNeverBlocks(t *testing.T) {
	m := twoRoleModel([]string{queryHeap, concludeLeak}, []string{`not json at all`})
	d, s := newDiag(t, "INC-1999.json", m)
	d.Challenge = ChallengeBlock
	r, _ := d.Run(context.Background(), s)
	if r.Diagnosis.ReportOnly || r.Diagnosis.Conclusion == nil {
		t.Fatalf("a failed review must not block: %+v", r.Diagnosis)
	}
	if len(r.Challenges) != 1 || r.Challenges[0].Status != "error" {
		t.Errorf("%+v", r.Challenges)
	}
}

func TestChallengeOffIsUntouched(t *testing.T) {
	m := twoRoleModel([]string{queryHeap, concludeLeak}, nil)
	d, s := newDiag(t, "INC-1999.json", m)
	r, _ := d.Run(context.Background(), s)
	if len(r.Challenges) != 0 || r.Diagnosis.Conclusion == nil {
		t.Fatalf("%+v", r)
	}
	for _, p := range m.prompts {
		if strings.Contains(p, "independent reviewer") {
			t.Error("no reviewer call when off")
		}
	}
}

func TestParseChallenge(t *testing.T) {
	c := parseChallenge(3, "text {\"status\":\"alternative\",\"reason\":\"r\",\"missing\":[\"a\"]} tail")
	if c.Status != "alternative" || c.Turn != 3 || len(c.Missing) != 1 {
		t.Errorf("%+v", c)
	}
	if parseChallenge(1, `{"status":"maybe"}`).Status != "error" {
		t.Error("unknown status is an error")
	}
}
