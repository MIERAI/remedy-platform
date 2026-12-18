package propose

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// writeFixer: lands any change by writing one file (the cold-start policy, not a plugin, is under test).
type writeFixer struct{}

func (writeFixer) Capabilities(context.Context, string) ([]string, error) {
	return []string{"revert-change"}, nil
}
func (writeFixer) Apply(_ context.Context, _ string, wd string, _ contract.Target, c contract.FixSpec) (contract.PluginResponse, error) {
	if err := os.WriteFile(filepath.Join(wd, "reverted.txt"), []byte(c.Op+" "+time.Now().String()), 0o644); err != nil {
		return contract.PluginResponse{}, err
	}
	return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, FilesChanged: []string{"reverted.txt"}, Summary: "reverted"}, nil
}

// noDraftForge hides the forge's OpenDraft.
type noDraftForge struct{ port.Forge }

func revertA() contract.Diagnosis {
	d := diagnosisA(0.93)
	d.By, d.Rule, d.Model, d.GateTier = "ai", "", "m1", contract.GateTierColdStart
	d.Fix = &contract.FixSpec{Plugin: "gitops", Op: "revert-change"}
	return d
}

// A cold-start root fix opens a draft with the low-trust title and lead paragraph, at most one per repo per day; a
// non-revert, a field left to a human, a second try or a forge without drafts → report only.
func TestColdStartProposal(t *testing.T) {
	ctx := context.Background()
	repo := targetRepo(t)
	p, fg, st, now := newProposer(t, writeFixer{})
	in := Input{Incident: "inc-1", Symptom: symptomA(repo), Diagnosis: revertA(), ColdStart: true}
	r, err := p.Handle(ctx, in)
	if err != nil || r.Action != ActionOpen || r.PR == nil {
		t.Fatalf("first: %+v %v", r, err)
	}
	m, _ := fg.Show(ctx, repo, r.PR.ID)
	if !m.Draft || !strings.HasPrefix(m.Title, "〔低信任: 这个类别还没有记录〕[remedy] ") || !strings.HasPrefix(m.Body, "> **平台在这里没有判对过的记录") {
		t.Fatalf("draft=%v title=%q body=%.80q", m.Draft, m.Title, m.Body)
	}
	d := in.Diagnosis
	if err := st.PutIncident(ctx, port.Incident{ID: "inc-1", State: "pr-open", Symptom: in.Symptom, Diagnosis: &d, Proposal: r.Proposal, PR: r.PR}); err != nil {
		t.Fatal(err)
	}
	// a second one for the same repo within 24h: report only (another incident, another symptom)
	in2 := in
	in2.Incident = "inc-2"
	in2.Symptom.Fingerprint, in2.Symptom.Target.API = "fp-other", "inventory.other"
	if r, err := p.Handle(ctx, in2); err != nil || r.Action != ActionNone || !strings.Contains(r.Reason, "冷启动 PR") {
		t.Fatalf("daily: %+v %v", r, err)
	}
	*now = now.Add(25 * time.Hour)
	if n, _ := ColdStartPRsSince(ctx, st, repo, now.Add(-24*time.Hour)); n != 0 {
		t.Errorf("after 25h: %d", n)
	}
	// refusals before anything is landed
	for name, mod := range map[string]func(*Input){
		"another op": func(i *Input) { i.Diagnosis.Fix = &contract.FixSpec{Plugin: "gitops", Op: "set-replicas", Value: 3} },
		"needs human": func(i *Input) {
			i.Diagnosis.Fix = &contract.FixSpec{Plugin: "gitops", Op: "revert-change", NeedsHuman: []string{"x"}}
		},
		"second try": func(i *Input) { i.PreviousFixes = []string{"old-proposal"} },
		"no draft":   func(*Input) { p.Forge = noDraftForge{fg} },
	} {
		i := in2
		i.Diagnosis = revertA()
		mod(&i)
		r, err := p.Handle(ctx, i)
		p.Forge = fg
		if err != nil || r.Action != ActionNone || !strings.Contains(r.Reason, "只出报告") {
			t.Errorf("%s: %+v %v", name, r, err)
		}
	}
	// without ColdStart the same diagnosis is a normal PR (the cold start's limits do not apply)
	i := in2
	i.ColdStart = false
	r, err = p.Handle(ctx, i)
	if err != nil || r.Action != ActionOpen {
		t.Fatalf("normal: %+v %v", r, err)
	}
	m, _ = fg.Show(ctx, repo, r.PR.ID)
	if m.Draft || strings.Contains(m.Title, "低信任") || strings.Contains(m.Body, "没有判对过") {
		t.Errorf("normal PR looks cold-start: %+v", m)
	}
}
