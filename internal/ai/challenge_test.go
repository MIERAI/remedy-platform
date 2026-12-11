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

const (
	contradicted = `{"status":"contradicted","reason":"the k8s document names another cause"}`
	gapWithCheck = `{"status":"gap","reason":"no blocker was shown","queries":[{"source":"bundle","expr":"k8s:last_reason"}]}`
	gapNoCheck   = `{"status":"gap","reason":"audit logs of the secret are missing","queries":[]}`
)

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

func TestGapChecksAreRunByThePlatformNotChargedAndShownToTheDiagnoser(t *testing.T) {
	m := twoRoleModel([]string{queryHeap, concludeLeak, concludeLeak}, []string{gapWithCheck, `{"status":"confirmed","reason":"ok"}`})
	d, s := newDiag(t, "INC-1999.json", m)
	d.Challenge = ChallengeRevise
	r, err := d.Run(context.Background(), s)
	if err != nil || r.Diagnosis.Conclusion == nil {
		t.Fatalf("%v %+v", err, r.Diagnosis)
	}
	if len(r.Challenges) != 2 || r.Challenges[0].Status != "gap" || r.Challenges[0].Ran != 1 {
		t.Fatalf("a gap with a check, run once: %+v", r.Challenges)
	}
	if r.Queries != 3 { // the diagnoser's own: queryHeap has three queries; the reviewer's check is not charged
		t.Errorf("queries charged to the diagnoser: %d", r.Queries)
	}
	last := m.prompts[len(m.prompts)-1]
	if !strings.Contains(last, "the platform ran these checks for the independent reviewer") && !anyPrompt(m, "the platform ran these checks for the independent reviewer") {
		t.Error("the checks must be shown to the diagnoser as the reviewer's")
	}
	if !anyPrompt(m, "found a gap in your conclusion: no blocker was shown") {
		t.Error("the diagnoser is told what the gap is")
	}
}

func anyPrompt(m *fakeModel, sub string) bool {
	for _, p := range m.prompts {
		if strings.Contains(p, sub) {
			return true
		}
	}
	return false
}

func TestGapWithoutAQueryChangesNothing(t *testing.T) {
	m := twoRoleModel([]string{queryHeap, concludeLeak}, []string{gapNoCheck})
	d, s := newDiag(t, "INC-1999.json", m)
	d.Challenge = ChallengeBlock
	r, _ := d.Run(context.Background(), s)
	if r.Diagnosis.ReportOnly || r.Diagnosis.Conclusion == nil {
		t.Fatalf("evidence nobody can supply is no reason to refuse: %+v", r.Diagnosis)
	}
	if len(r.Challenges) != 1 || r.Challenges[0].Status != "gap-unobtainable" || r.Turns != 2 {
		t.Errorf("recorded as unobtainable, no extra turn: %+v turns=%d", r.Challenges, r.Turns)
	}
}

func TestContradictedGoesBackOnceAndTheFinalStandsInRevise(t *testing.T) {
	m := twoRoleModel([]string{queryHeap, concludeLeak, concludeLeak}, []string{contradicted, contradicted})
	d, s := newDiag(t, "INC-1999.json", m)
	d.Challenge = ChallengeRevise
	r, err := d.Run(context.Background(), s)
	if err != nil || r.Diagnosis.Conclusion == nil || r.Diagnosis.ReportOnly {
		t.Fatalf("revise never blocks: %v %+v", err, r.Diagnosis)
	}
	if len(r.Challenges) != 2 {
		t.Fatalf("reviewed twice: %+v", r.Challenges)
	}
	if !anyPrompt(m, "did not confirm your conclusion (contradicted): the k8s document names another cause") {
		t.Error("the diagnoser must be told the objection")
	}
}

func TestBlockOnlyForContradictedOrAlternative(t *testing.T) {
	m := twoRoleModel([]string{queryHeap, concludeLeak, concludeLeak}, []string{contradicted, contradicted})
	d, s := newDiag(t, "INC-1999.json", m)
	d.Challenge = ChallengeBlock
	r, _ := d.Run(context.Background(), s)
	dg := r.Diagnosis
	if !dg.ReportOnly || dg.Conclusion == nil || dg.Conclusion.Category != "memory_leak" {
		t.Fatalf("report-only with the conclusion written out: %+v", dg)
	}
	if !strings.Contains(dg.Reason, "reviewer did not confirm (contradicted)") {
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
	if len(r.Challenges) != 0 || r.Diagnosis.Conclusion == nil || anyPrompt(m, "independent reviewer") {
		t.Fatalf("%+v", r)
	}
}

func TestReviewerSeesTheQueryLanguagesAndTheRules(t *testing.T) {
	m := twoRoleModel([]string{queryHeap, concludeLeak}, []string{`{"status":"confirmed"}`})
	d, s := newDiag(t, "INC-1999.json", m)
	d.Challenge = ChallengeRevise
	if _, err := d.Run(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if !anyPrompt(m, "SOURCES THE PLATFORM CAN QUERY") || !anyPrompt(m, "not \"insufficient\" because of evidence nobody can supply") {
		t.Error("the reviewer must know what can be queried and not to ask for the impossible")
	}
}

func TestParseChallenge(t *testing.T) {
	c := parseChallenge(3, "text {\"status\":\"gap\",\"reason\":\"r\",\"queries\":[{\"source\":\"s\",\"expr\":\"e\"},{\"source\":\"\",\"expr\":\"x\"}]} tail")
	if c.Status != "gap" || c.Turn != 3 || len(c.Queries) != 1 {
		t.Errorf("an empty source is dropped: %+v", c)
	}
	if parseChallenge(1, `{"status":"insufficient"}`).Status != "error" {
		t.Error("the old status is unknown now")
	}
	if parseChallenge(1, `{"status":"gap","queries":[]}`).Status != "gap-unobtainable" {
		t.Error("a gap with no query is unobtainable")
	}
}
