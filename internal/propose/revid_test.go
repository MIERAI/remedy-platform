package propose

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// markFixer: a fixer for ops without fields (revert-change, restart): it changes a file in the working copy, a
// different content on every call, so every call has something to commit.
type markFixer struct{ n int }

func (f *markFixer) Capabilities(context.Context, string) ([]string, error) {
	return []string{"revert-change", "restart"}, nil
}

func (f *markFixer) Apply(_ context.Context, _ string, wd string, _ contract.Target, c contract.FixSpec) (contract.PluginResponse, error) {
	f.n++
	file := filepath.Join(wd, "marker.txt")
	if err := os.WriteFile(file, []byte(fmt.Sprintf("%s %d\n", c.Op, f.n)), 0o644); err != nil {
		return contract.PluginResponse{}, err
	}
	return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, FilesChanged: []string{"marker.txt"}, Summary: c.Op}, nil
}

func fieldlessSymptom(repo, commit string) contract.Symptom {
	s := contract.Symptom{Schema: contract.SchemaSymptom, ID: "sym-f", Fingerprint: "fp-f", Kind: "availability-burn",
		Target:   contract.Target{Kind: "k8s-workload", Name: "web", Namespace: "storefront", Repo: repo},
		Source:   "alertmanager",
		StartsAt: t0, Summary: "web pods not ready"}
	if commit != "" {
		s.Target.Labels = map[string]string{contract.LabelRepoCommit: commit}
	}
	return s
}

func fieldlessDiagnosis(op string) contract.Diagnosis {
	return contract.Diagnosis{Schema: contract.SchemaDiagnosis, ID: "diag-f", Symptom: "sym-f", By: "ai", Model: "m",
		Hypotheses: []contract.Hypothesis{{Accepted: true, Claims: []contract.Claim{
			{Evidence: contract.Evidence{Name: "not_ready", Source: "prometheus", Query: "q", Value: f64(1), At: t0}, Holds: true},
		}}},
		Conclusion: &contract.Conclusion{Cause: "a config change", Category: "config_regression", Layer: contract.L1Config, Confidence: 0.9},
		Fix:        &contract.FixSpec{Plugin: "gitops", Op: op},
		Verify:     &contract.VerifySpec{Source: "prometheus", Query: "q", Expect: "< 1", Within: "10m"},
		At:         t0}
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// a revert-change carries no fields: its id has to tell commits apart (a second revert of the same target, an
// undo, is another proposal), and must not depend on the incident or the time
func TestFieldlessProposalIDCarriesTheCommit(t *testing.T) {
	build := func(inc, commit string, at int) contract.Proposal {
		t.Helper()
		p, err := Build(inc, fieldlessSymptom("/r", commit), fieldlessDiagnosis("revert-change"), nil, t0.Add(time.Duration(at)*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, a2 := build("inc-1", "aaaaaaaaaaaa", 0), build("inc-2", "aaaaaaaaaaaa", 5)
	b := build("inc-3", "bbbbbbbbbbbb", 0)
	if a.ID != a2.ID {
		t.Fatalf("same commit, other incident: %s vs %s", a.ID, a2.ID)
	}
	if a.ID == b.ID || Branch(a.ID) == Branch(b.ID) {
		t.Fatalf("other commit, same id/branch: %s vs %s", a.ID, b.ID)
	}
	if !strings.Contains(a.ID, "aaaaaaa") {
		t.Fatalf("id %q does not show the commit", a.ID)
	}
	// no commit fact (absent, "none", empty): the id is the plain one, as before
	plain := build("inc-4", "", 0).ID
	if got := build("inc-5", "none", 0).ID; got != plain {
		t.Fatalf("none: %s vs %s", got, plain)
	}
	if strings.Contains(plain, "aaaaaaa") || len(plain) != len("config_regression/web/")+8 {
		t.Fatalf("plain id = %s", plain)
	}
	// a change with fields keeps its id whatever the commit label says
	d := fieldlessDiagnosis("set-replicas")
	d.Fix.Fields = map[string]any{"replicas": 3}
	x, _ := Build("i", fieldlessSymptom("/r", "aaaaaaaaaaaa"), d, nil, t0)
	y, _ := Build("i", fieldlessSymptom("/r", "bbbbbbbbbbbb"), d, nil, t0)
	if x.ID != y.ID || len(x.ID) != len("config_regression/web/")+8 {
		t.Fatalf("change with fields: %s vs %s", x.ID, y.ID)
	}
}

// the same proposal twice in one event is one PR (a comment); the same op on the same target after the first PR
// was merged is a new round with its own id and branch, whatever the op
func TestFieldlessProposalRounds(t *testing.T) {
	for _, op := range []string{"revert-change", "restart"} {
		t.Run(op, func(t *testing.T) {
			ctx := context.Background()
			repo := targetRepo(t)
			p, fg, _, _ := newProposer(t, &markFixer{})
			in := Input{Incident: "inc-1", Symptom: fieldlessSymptom(repo, ""), Diagnosis: fieldlessDiagnosis(op)}

			r1, err := p.Handle(ctx, in)
			if err != nil || r1.Action != ActionOpen {
				t.Fatalf("first: %+v %v", r1, err)
			}
			in.Incident = "inc-1b" // the same event shows again: no second PR
			r1b, err := p.Handle(ctx, in)
			if err != nil || r1b.Action != ActionComment || r1b.Proposal.ID != r1.Proposal.ID {
				t.Fatalf("repeat: %+v %v", r1b, err)
			}
			if prs, _ := fg.List(ctx, repo); len(prs) != 1 {
				t.Fatalf("prs = %d", len(prs))
			}

			if err := fg.Merge(ctx, repo, r1.PR.Branch); err != nil {
				t.Fatal(err)
			}
			in.Incident = "inc-2" // later: the same op on the same target again
			r2, err := p.Handle(ctx, in)
			if err != nil || r2.Action != ActionOpen {
				t.Fatalf("second round: %+v %v", r2, err)
			}
			if r2.Proposal.ID == r1.Proposal.ID || r2.PR.Branch == r1.PR.Branch {
				t.Fatalf("second round reuses id/branch: %s / %s", r2.Proposal.ID, r2.PR.Branch)
			}
			if r2.PR.Branch != Branch(r2.Proposal.ID) {
				t.Fatalf("branch %s is not the branch of id %s", r2.PR.Branch, r2.Proposal.ID)
			}
			// the old PR is still there, merged; the second can be merged too (its own branch)
			if old, _ := fg.Get(ctx, repo, r1.PR.Branch); old.State != "merged" {
				t.Fatalf("round 1 state = %s", old.State)
			}
			in.Incident = "inc-2b"
			if r, err := p.Handle(ctx, in); err != nil || r.Action != ActionComment || r.Proposal.ID != r2.Proposal.ID {
				t.Fatalf("repeat of round 2: %+v %v", r, err)
			}
			if err := fg.Merge(ctx, repo, r2.PR.Branch); err != nil {
				t.Fatalf("merge of round 2: %v", err)
			}

			in.Incident = "inc-3"
			r3, err := p.Handle(ctx, in)
			if err != nil || r3.Action != ActionOpen || r3.Proposal.ID == r2.Proposal.ID || r3.Proposal.ID == r1.Proposal.ID {
				t.Fatalf("third round: %+v %v", r3, err)
			}

			// a fix an incident already tried (whichever round) is not tried again by that incident
			in.Incident, in.PreviousFixes = "inc-4", []string{r2.Proposal.ID}
			if r, err := p.Handle(ctx, in); err != nil || r.Action != ActionNone || !strings.Contains(r.Reason, "已经试过") {
				t.Fatalf("tried: %+v %v", r, err)
			}
		})
	}
}

// a closed (rejected) PR is not a new round: the id stays, so the rejection memory still applies and the closed
// branch is replaced when the proposal is made again
func TestFieldlessClosedPRKeepsItsID(t *testing.T) {
	ctx := context.Background()
	repo := targetRepo(t)
	p, fg, _, _ := newProposer(t, &markFixer{})
	in := Input{Incident: "inc-1", Symptom: fieldlessSymptom(repo, ""), Diagnosis: fieldlessDiagnosis("restart")}
	r1, err := p.Handle(ctx, in)
	if err != nil || r1.Action != ActionOpen {
		t.Fatalf("%+v %v", r1, err)
	}
	if err := fg.Close(ctx, repo, r1.PR.Branch, "no"); err != nil {
		t.Fatal(err)
	}
	in.Incident = "inc-2"
	r2, err := p.Handle(ctx, in)
	if err != nil || r2.Action != ActionOpen || r2.Proposal.ID != r1.Proposal.ID {
		t.Fatalf("%+v %v", r2, err)
	}
}

func TestBaseID(t *testing.T) {
	for in, want := range map[string]string{
		"config_regression/web/f4538366":            "config_regression/web/f4538366",
		"config_regression/web/f4538366-aaaaaaa":    "config_regression/web/f4538366-aaaaaaa",
		"config_regression/web/f4538366-aaaaaaa-r2": "config_regression/web/f4538366-aaaaaaa",
		"unknown/web/8be77330-r12":                  "unknown/web/8be77330",
		"unknown/web-r2/8be77330":                   "unknown/web-r2/8be77330",
	} {
		if got := BaseID(in); got != want {
			t.Errorf("BaseID(%q) = %q, want %q", in, got, want)
		}
	}
	if !SameProposal("unknown/web/8be77330-r3", "unknown/web/8be77330") || SameProposal("unknown/web/8be77330", "unknown/api/8be77330") {
		t.Error("SameProposal")
	}
}

var _ port.Fixer = (*markFixer)(nil)

// stale open metadata (its branch was deleted by a reset) is no open PR: the proposal opens a new one instead of
// only commenting on a PR nobody can merge
func TestStalePRMetadataDoesNotSuppressTheProposal(t *testing.T) {
	ctx := context.Background()
	repo := targetRepo(t)
	p, fg, _, _ := newProposer(t, &markFixer{})
	in := Input{Incident: "inc-1", Symptom: fieldlessSymptom(repo, "abcdef123456"), Diagnosis: fieldlessDiagnosis("revert-change")}
	r1, err := p.Handle(ctx, in)
	if err != nil || r1.Action != ActionOpen {
		t.Fatalf("%+v %v", r1, err)
	}
	gitIn(t, repo, "branch", "-D", r1.PR.Branch) // the harness reset: branch gone, metadata left
	in.Incident = "inc-2"
	r2, err := p.Handle(ctx, in)
	if err != nil || r2.Action != ActionOpen || r2.PR.State != "open" {
		t.Fatalf("after reset: %+v %v", r2, err)
	}
	if err := fg.Merge(ctx, repo, r2.PR.Branch); err != nil {
		t.Fatalf("the new PR can be merged: %v", err)
	}
}

// RoundAfterMerge (verify.revert_review): a change with fields whose branch has a merged PR is proposed again under a
// new round (a fix the revert review gave back); off, it keeps its id as before.
func TestRoundAfterMerge(t *testing.T) {
	for _, on := range []bool{false, true} {
		ctx := context.Background()
		repo := targetRepo(t)
		p, fg, _, _ := newProposer(t, &markFixer{})
		p.RoundAfterMerge = on
		d := fieldlessDiagnosis("set-replicas")
		d.Fix.Fields = map[string]any{"replicas": 3}
		in := Input{Incident: "inc-1", Symptom: fieldlessSymptom(repo, ""), Diagnosis: d}
		r1, err := p.Handle(ctx, in)
		if err != nil || r1.Action != ActionOpen {
			t.Fatalf("first: %+v %v", r1, err)
		}
		if err := fg.Merge(ctx, repo, r1.PR.Branch); err != nil {
			t.Fatal(err)
		}
		in.Incident = "inc-1"
		r2, err := p.Handle(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if got := r2.Proposal.ID != r1.Proposal.ID; got != on {
			t.Fatalf("on=%v: %s then %s", on, r1.Proposal.ID, r2.Proposal.ID)
		}
		if on && (r2.Action != ActionOpen || !SameProposal(r1.Proposal.ID, r2.Proposal.ID)) {
			t.Fatalf("round: %+v", r2)
		}
	}
}
