package propose

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// leakWithMitigation: an AI memory_leak diagnosis — root L3 (issue), mitigation: raise the limit.
func leakWithMitigation() contract.Diagnosis {
	d := gitopsDiagnosis("memory_leak", contract.FixSpec{Plugin: "issue", Op: "open-issue", Fields: map[string]any{"title": "heap leak"}}, nil)
	d.Conclusion.Layer = contract.L3Code
	d.Mitigation = &contract.Mitigation{Fix: contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "256Mi"}}}
	return d
}

var mitigationDefaults = map[string]contract.VerifySpec{
	"*": {Source: "prometheus", Query: `sum(increase(kube_pod_container_status_restarts_total{namespace="$namespace",pod=~"$name-.*"}[10m])) or vector(0)`, Expect: "== 0"},
}

func TestBuildMitigation(t *testing.T) {
	d := leakWithMitigation()
	p, err := BuildMitigation("inc-1", gitopsSymptom(), d, mitigationDefaults, t0)
	if err != nil {
		t.Fatal(err)
	}
	if p.Track != contract.TrackMitigation || p.Layer != contract.L3Code || p.Category != "memory_leak" || !strings.HasPrefix(p.ID, "mitigation-set-resources/api/") {
		t.Fatalf("%+v", p)
	}
	v := p.Verify
	if v == nil || !v.Mitigation || v.Within != DefaultMitigationWithin || v.Hold != DefaultMitigationHold || !strings.Contains(v.Query, `namespace="storefront-prod",pod=~"api-.*"`) {
		t.Fatalf("verify %+v", v)
	}
	if mitigationDefaults["*"].Within != "" {
		t.Fatal("template modified")
	}
	// an op-specific default wins over "*"
	defs := map[string]contract.VerifySpec{"*": mitigationDefaults["*"], "set-resources": {Source: "prometheus", Query: "x", Expect: "== 0", Within: "1h"}}
	if p, _ := BuildMitigation("inc-1", gitopsSymptom(), d, defs, t0); p.Verify.Query != "x" || p.Verify.Within != "1h" {
		t.Fatalf("%+v", p.Verify)
	}
	// not eligible
	for name, mod := range map[string]func(*contract.Diagnosis){
		"none":          func(d *contract.Diagnosis) { d.Mitigation = nil },
		"report-only":   func(d *contract.Diagnosis) { d.Mitigation.ReportOnly, d.Mitigation.Reason = true, "闸门" },
		"L0":            func(d *contract.Diagnosis) { d.Conclusion.Layer = contract.L0NoFix },
		"no conclusion": func(d *contract.Diagnosis) { d.Conclusion = nil },
		"excluded":      func(d *contract.Diagnosis) { d.Excludes = append(d.Excludes, "L1-more-memory") },
	} {
		d := leakWithMitigation()
		mod(&d)
		if _, err := BuildMitigation("inc-1", gitopsSymptom(), d, mitigationDefaults, t0); !errors.Is(err, ErrNoProposal) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The mitigation track opens its own PR even though the root is L3 (code level, never a PR).
func TestHandleMitigationTrack(t *testing.T) {
	p, f := scopeProposer(t, nil)
	p.MitigationDefaults = mitigationDefaults
	in := Input{Incident: "inc-1", Symptom: gitopsSymptom(), Diagnosis: leakWithMitigation(), Track: contract.TrackMitigation}
	r, err := p.Handle(context.Background(), in)
	if err != nil || r.Action != ActionOpen || len(f.opened) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	body := f.opened[0]
	for _, s := range []string{"## 为什么先止血", "这是止血, 不是根因修法", "永远不会记为「修好」", "类别 `memory_leak`,根因的修复层 L3 代码", "调整容器的资源(limits.memory 256Mi)"} {
		if !strings.Contains(body, s) {
			t.Errorf("body lacks %q:\n%s", s, body)
		}
	}
	if Title(*r.Proposal) != "[remedy] 止血 storefront-prod/api: 调整容器的资源(limits.memory 256Mi)" {
		t.Fatal(Title(*r.Proposal))
	}
	// the root track of the same diagnosis: code level → report-only with the issue draft
	in.Track = ""
	r, err = p.Handle(context.Background(), in)
	if err != nil || r.Action != ActionNone || !strings.Contains(r.Reason, "代码层的问题不开 PR") {
		t.Fatalf("root: %+v %v", r, err)
	}
	// no verify for the mitigation → none, but the proposal is kept for the report
	p.MitigationDefaults = nil
	in.Track = contract.TrackMitigation
	r, err = p.Handle(context.Background(), in)
	if err != nil || r.Action != ActionNone || r.Proposal == nil || !strings.Contains(r.Reason, "verify.mitigation") {
		t.Fatalf("no verify: %+v %v", r, err)
	}
}

type refuser struct{}

func (refuser) Capabilities(context.Context, string) ([]string, error) { return nil, nil }
func (refuser) Apply(context.Context, string, string, contract.Target, contract.FixSpec) (contract.PluginResponse, error) {
	return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: false, Error: "判断不了上一个版本"}, nil
}

// trackFixer records the fields the plugin saw.
type trackFixer struct{ got map[string]any }

func (f *trackFixer) Capabilities(context.Context, string) ([]string, error) { return nil, nil }
func (f *trackFixer) Apply(_ context.Context, _ string, _ string, _ contract.Target, c contract.FixSpec) (contract.PluginResponse, error) {
	f.got = c.Fields
	return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, Summary: "ok"}, nil
}

func TestOpenerTrackAndRefusal(t *testing.T) {
	p, _ := scopeProposer(t, nil)
	p.MitigationDefaults = mitigationDefaults
	tf := &trackFixer{}
	p.Fixer = tf
	in := Input{Incident: "inc-1", Symptom: gitopsSymptom(), Diagnosis: leakWithMitigation(), Track: contract.TrackMitigation}
	if _, err := p.Handle(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if tf.got[TrackField] != contract.TrackMitigation || tf.got[ProposalField] == nil {
		t.Fatalf("%v", tf.got)
	}
	p.Fixer = refuser{}
	p.Forge = &recForge{t: t}
	in.Incident = "inc-2"
	if _, err := p.Handle(context.Background(), in); !errors.Is(err, ErrFixerRefused) {
		t.Fatalf("refusal: %v", err)
	}
	var _ port.Fixer = refuser{}
	// the real plugin client reports a refusal as an error as well: still a refusal, with its reason
	p.Fixer = clientRefuser{}
	in.Incident = "inc-3"
	_, err := p.Handle(context.Background(), in)
	var ref *Refusal
	if !errors.As(err, &ref) || ref.Track != contract.TrackMitigation || ref.Reason != "判断不了上一个版本" {
		t.Fatalf("client refusal: %v", err)
	}
}

type clientRefuser struct{}

func (clientRefuser) Capabilities(context.Context, string) ([]string, error) { return nil, nil }
func (clientRefuser) Apply(context.Context, string, string, contract.Target, contract.FixSpec) (contract.PluginResponse, error) {
	return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: false, Error: "判断不了上一个版本"}, errors.New("fixer: plugin gitops apply: 判断不了上一个版本")
}
