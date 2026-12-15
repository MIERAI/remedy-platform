package deploc

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/context/recentchange"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

// suspectWithCommit: the symptom of web after Enrich, postgres the suspect with its own commit (nodeSelector) and
// rollout.
func suspectWithCommit(t *testing.T) contract.Symptom {
	t.Helper()
	p := provider(brokenDB())
	p.Changes = recentchange.New(promRC{}, 0)
	p.RepoFacts = func(_, _, name string, _ time.Time) map[string]string {
		if name != "postgres" {
			return map[string]string{contract.LabelRepoCommit: "none"}
		}
		return map[string]string{contract.LabelRepoCommit: "abcdef123456", contract.LabelRepoCommitLead: "600",
			contract.LabelRepoCommitSubject: "pin postgres", contract.LabelRepoCommitFiles: "base/postgres.yaml", contract.LabelRepoCommitPaths: "nodeSelector"}
	}
	s := sym()
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

var fxOn = axisrules.Fixes{Origin: true, StrayOverDrift: true, DriftMemory: true, RevertUpstream: true}

// With the switch off the stage's diagnosis is byte for byte what it was (the other switches as the server sets them).
func TestStageRevertUpstreamOffUnchanged(t *testing.T) {
	s := suspectWithCommit(t)
	now := func() time.Time { return start.Add(5 * time.Minute) }
	for _, where := range []string{"", "caller"} {
		before, ok1 := Stage{Vocab: decide.VocabV02, Where: where, Now: now}.Conclude(s)
		off, ok2 := Stage{Vocab: decide.VocabV02, Where: where, Now: now, Fixes: axisrules.Fixes{Origin: true, StrayOverDrift: true, DriftMemory: true}}.Conclude(s)
		if ok1 != ok2 || !reflect.DeepEqual(before, off) {
			t.Fatalf("where %q: off differs:\n%+v\n%+v", where, before, off)
		}
		if !off.ReportOnly || off.Fix != nil || !strings.Contains(off.Reason, "revert-change") {
			t.Fatalf("where %q: %+v", where, off)
		}
	}
}

// With the switch on: the suspect's own commit and rollout, at a place a revert fixes → revert-change naming the
// suspect, not report-only; the labels Enrich wrote are the facts axisrules reads for that culprit.
func TestStageRevertUpstreamOn(t *testing.T) {
	s := suspectWithCommit(t)
	d, ok := Stage{Vocab: decide.VocabV02, Fixes: fxOn}.Conclude(s)
	if !ok {
		t.Fatal("no conclusion")
	}
	want := &contract.FixSpec{Plugin: "gitops", Op: decide.OpRevertChange, Fields: map[string]any{"kind": "Deployment", "name": "postgres"}}
	if d.ReportOnly || !reflect.DeepEqual(d.Fix, want) || d.Conclusion.Origin != "gitops_change" || d.Conclusion.Where != "scheduling" {
		t.Fatalf("%+v / %+v", d, d.Conclusion)
	}
	if d.Target == nil || d.Target.Name != "postgres" || !strings.Contains(d.Reason, "abcdef123456") || strings.Contains(d.Reason, "revert-change") {
		t.Fatalf("target %+v reason %q", d.Target, d.Reason)
	}
	f, kind, name, ok := axisrules.FactsOfUpstream(s.Target, d.Conclusion.CulpritObject)
	if !ok || kind != "Deployment" || name != "postgres" || f.Repo != axisrules.RepoYes || !f.Rollout || strings.Join(f.CommitPaths, ",") != "nodeSelector" {
		t.Fatalf("facts of the culprit from the stage's labels: %+v %s %s %v", f, kind, name, ok)
	}
	// the place as the caller sees it (dependency): not one a revert fixes → report-only, the reason says so
	d, _ = Stage{Vocab: decide.VocabV02, Where: "caller", Fixes: fxOn}.Conclude(s)
	if !d.ReportOnly || d.Fix != nil || !strings.Contains(d.Reason, "dependency") {
		t.Fatalf("caller: %+v", d)
	}
	// no change finding for the suspect: as without the switch
	s.Target.Labels[LabelChange] = "0"
	off, _ := Stage{Vocab: decide.VocabV02}.Conclude(s)
	on, _ := Stage{Vocab: decide.VocabV02, Fixes: fxOn}.Conclude(s)
	off.At, on.At = time.Time{}, time.Time{}
	for i := range off.Hypotheses[0].Claims {
		off.Hypotheses[0].Claims[i].Evidence.At, on.Hypotheses[0].Claims[i].Evidence.At = time.Time{}, time.Time{}
	}
	if !reflect.DeepEqual(off, on) || on.Fix != nil {
		t.Fatalf("no commit fact:\n%+v\n%+v", off, on)
	}
}
