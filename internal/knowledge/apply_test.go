package knowledge

import (
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestPlanAndApply(t *testing.T) {
	r := StatsReport{Policy: DefaultPolicy, Entries: []EntryStats{
		{Ref: "a@1", ID: "a", Version: "1", Kind: KindRule, Status: StatusShadow, InSet: true, ShadowStreak: 3, RuleStatus: StatusActive},
		{Ref: "b@1", ID: "b", Version: "1", Kind: KindRule, Status: StatusActive, InSet: true, RuleStatus: StatusActive},
		{Ref: "c@2", ID: "c", Version: "2", InSet: false, RuleStatus: StatusShadow},
		{Ref: "diffdx:t@1", ID: "diffdx:t", Version: "1", Kind: KindTree, Status: StatusActive, InSet: true, Failures: 1, RuleStatus: StatusShadow},
	}}
	ts := Plan(r)
	if len(ts) != 2 || ts[0].ID != "a" || ts[0].Skip != "" || ts[1].ID != "diffdx:t" || ts[1].Skip == "" {
		t.Fatalf("%+v", ts)
	}
	if !strings.HasPrefix(ts[0].Why, "shadow → active: 3 consecutive correct") || !strings.Contains(ts[0].Why, PolicyVersion) {
		t.Error(ts[0].Why)
	}
	if !strings.Contains(ts[1].Why, "1 failed verifications") {
		t.Error(ts[1].Why)
	}
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	env := contract.KnowledgeEnvelope{ID: "a", Version: 1, Status: StatusShadow}
	if err := ts[0].Apply(&env, "br", now); err != nil {
		t.Fatal(err)
	}
	if env.Status != StatusActive || len(env.History) != 1 || env.History[0].PR != "br" || !env.History[0].At.Equal(now) {
		t.Errorf("%+v", env)
	}
	for _, bad := range []contract.KnowledgeEnvelope{{ID: "x", Version: 1, Status: StatusShadow},
		{ID: "a", Version: 2, Status: StatusShadow}, {ID: "a", Version: 1, Status: StatusDemoted}} {
		if err := ts[0].Apply(&bad, "", now); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}
