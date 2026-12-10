package server

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// refusingFixer: the fixer plugin answers and refuses every change.
type refusingFixer struct{ why string }

func (refusingFixer) Capabilities(context.Context, string) ([]string, error) { return nil, nil }
func (f refusingFixer) Apply(context.Context, string, string, contract.Target, contract.FixSpec) (contract.PluginResponse, error) {
	return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: false, Error: f.why}, nil
}

// PR mode: the fixer plugin refuses the rollback, the incident ends report-only (the root fix is code level). The
// incident record (outcome) and the report written for it say which change was given up and why.
func TestRefusedChangeReasonInRecordAndReport(t *testing.T) {
	const why = "拒绝: storefront/overlays/prod/kustomization.yaml 没有镜像 ghcr.io/example/storefront-api 的 images 项"
	h := newMitHarness(t, Options{})
	h.s.d.Proposer.(*ProposeAdapter).P.Fixer = refusingFixer{why}
	r := h.once(t)
	inc := h.only(t)
	if inc.State != StateReportOnly || h.forge.n != 0 {
		t.Fatalf("state %s PRs %d", inc.State, h.forge.n)
	}
	if o := inc.Outcome; o == nil || !strings.Contains(o.Note, "修复插件拒绝: "+why) || len(h.ledger.got) != 1 || !strings.Contains(h.ledger.got[0].Note, why) {
		t.Fatalf("outcome %+v ledger %+v", inc.Outcome, h.ledger.got)
	}
	if len(r.Reports) != 1 {
		t.Fatalf("no report written: %+v", r)
	}
	b, err := os.ReadFile(r.Reports[0])
	if err != nil {
		t.Fatal(err)
	}
	md := string(b)
	for _, s := range []string{"**修复插件拒绝了这个止血修法**，没有开 PR：修复插件拒绝: " + why, "事件以「只出报告」结束，原因：", "`gitops/rollback`"} {
		if !strings.Contains(md, s) {
			t.Errorf("report lacks %q:\n%s", s, md)
		}
	}
	if strings.Contains(md, "mode: report-only") || strings.Contains(md, "止血闸门") {
		t.Errorf("report blames the mode / the gate:\n%s", md)
	}
}

// Negative: a mitigation that opens its PR writes no report; report-only mode keeps its own reason text.
func TestNoEndReportWhenPROpens(t *testing.T) {
	h := newMitHarness(t, Options{})
	if r := h.once(t); len(r.Reports) != 0 || len(r.PRs) != 1 {
		t.Fatalf("%+v", r)
	}
	h = newMitHarness(t, Options{ReportOnly: true})
	h.once(t)
	if md := RenderReport(h.only(t), nil); !strings.Contains(md, "mode: report-only") || strings.Contains(md, "事件以「只出报告」结束") {
		t.Fatalf("report-only mode report:\n%s", md)
	}
}
