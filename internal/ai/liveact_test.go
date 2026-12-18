package ai

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/live"
)

func liveIn() LiveActionInput {
	return LiveActionInput{Namespace: "shop", Sources: []string{"exec", "prometheus"},
		Symptom: contract.Symptom{Kind: "availability-burn", Target: contract.Target{Namespace: "shop", Name: "web"}},
		Diagnosis: contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "db_internal", Where: "db_internal", Cause: "database renamed"},
			ReportOnly: true, Reason: "a human changes the database"}}
}

func TestParseLiveAction(t *testing.T) {
	in := liveIn()
	f, why, err := ParseLiveAction("ok:\n"+`{"op":"exec","kind":"Deployment","name":"postgres","container":"postgres","command":"psql -c 'ALTER DATABASE a RENAME TO app'","why":"rename back","check":{"source":"exec","query":"exec:deploy/postgres psql -tAc 'select 1'","expect":"== 1"}}`, in)
	if err != nil || f == nil || f.Plugin != live.Plugin || f.Op != live.OpExec || f.Fields["namespace"] != "shop" || f.Fields["container"] != "postgres" || why != "rename back" {
		t.Fatalf("%+v %q %v", f, why, err)
	}
	if f.Fields[live.FieldCheckSource] != "exec" {
		t.Errorf("check dropped: %+v", f.Fields)
	}
	f, _, err = ParseLiveAction(`{"op":"k8s-patch","kind":"podmonitor","name":"storefront","namespace":"monitoring","patch_type":"json","patch":[{"op":"remove","path":"/spec/a"}]}`, in)
	if err != nil || f.Fields["patch"] != `[{"op":"remove","path":"/spec/a"}]` || f.Fields["namespace"] != "monitoring" {
		t.Fatalf("%+v %v", f, err)
	}
	f, _, err = ParseLiveAction(`{"op":"k8s-delete","kind":"mutatingwebhookconfiguration","name":"orphan","namespace":"","check":{"source":"nowhere","query":"x","expect":"== 0"}}`, in)
	if err != nil || f.Fields["namespace"] != "" || f.Fields[live.FieldCheckSource] != nil {
		t.Fatalf("%+v %v", f, err)
	}
	if f, why, err := ParseLiveAction(`{"op":null,"why":"nothing helps"}`, in); f != nil || err != nil || why != "nothing helps" {
		t.Errorf("none: %+v %q %v", f, why, err)
	}
	for _, bad := range []string{`no json`, `{"op":"free"}`, `{"op":"rm-rf"}`, `{"op":"exec","kind":"Pod","name":"x"}`, `{"op":"restart","kind":"CronJob","name":"x"}`} {
		if _, _, err := ParseLiveAction(bad, in); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
}

type twoReplies struct{ r []string }

func (m *twoReplies) ID() string { return "m" }
func (m *twoReplies) Complete(context.Context, string) (string, error) {
	x := m.r[0]
	m.r = m.r[1:]
	return x, nil
}

func TestLiveActionRetriesOnce(t *testing.T) {
	m := &twoReplies{r: []string{`{"op":"exec"}`, `{"op":"restart","kind":"Deployment","name":"postgres"}`}}
	f, _, _, err := LiveAction(context.Background(), m, liveIn())
	if err != nil || f == nil || f.Op != live.OpRestart {
		t.Fatalf("%+v %v", f, err)
	}
	if p := LiveActionPrompt(liveIn()); !strings.Contains(p, "database renamed") || !strings.Contains(p, "k8s-delete") {
		t.Errorf("prompt %s", p)
	}
}
