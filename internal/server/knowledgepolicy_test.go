package server

import (
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/knowledge"
	"github.com/MIERAI/remedy-platform/internal/port"
)

func TestKnowledgePolicySection(t *testing.T) {
	c, err := loadYAML(t, labBase)
	if err != nil || c.KnowledgePolicy() != knowledge.DefaultPolicy {
		t.Fatalf("no section: %v %+v", err, c.KnowledgePolicy())
	}
	c, err = loadYAML(t, labBase+"knowledge_policy: {version: remedy.knowledge-policy/v1, candidate: {min_verified_cases: 3}, "+
		"screen: {max_false_fires: 1}, promote: {consecutive_correct: 5}, demote: {demoted_failures: 3, window: 6}}\n")
	want := knowledge.DefaultPolicy
	want.MinVerifiedCases, want.MaxFalseFires, want.PromoteConsecutive, want.DemoteFailures, want.Window = 3, 1, 5, 3, 6
	if err != nil || c.KnowledgePolicy() != want {
		t.Fatalf("items: %v %+v", err, c.KnowledgePolicy())
	}
	for _, tc := range []struct{ body, err string }{
		{"knowledge_policy: {screen: {max_false_fires: 0}}\n", "knowledge_policy.version"},
		{"knowledge_policy: {version: remedy.knowledge-policy/v2}\n", "knowledge_policy.version"},
		{"knowledge_policy: {version: remedy.knowledge-policy/v1, candidate: {min_verified_cases: 0}}\n", "min_verified_cases"},
		{"knowledge_policy: {version: remedy.knowledge-policy/v1, demote: {demoted_failures: 6}}\n", "demoted_failures"},
	} {
		if _, err := loadYAML(t, labBase+tc.body); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q: err = %v, want %q", tc.body, err, tc.err)
		}
	}
}

// A correlated incident's outcome names the lead whose diagnosis it shares (statistics skip it); others do not.
func TestOutcomeSharedFrom(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	inc := port.Incident{ID: "lat", Diagnosis: &contract.Diagnosis{Source: "correlated:avail", Entry: "r@1"}}
	if o := outcome(inc, contract.OutcomeReportOnly, now, ""); o.SharedFrom != "avail" || o.Entry != "r@1" {
		t.Fatalf("%+v", o)
	}
	inc.Diagnosis.Source = ""
	if o := outcome(inc, contract.OutcomeReportOnly, now, ""); o.SharedFrom != "" {
		t.Fatalf("%+v", o)
	}
}
