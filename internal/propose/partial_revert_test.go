package propose

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// capFixer records the change the plugin receives.
type capFixer struct{ got contract.FixSpec }

func (f *capFixer) Capabilities(context.Context, string) ([]string, error) {
	return []string{"revert-change"}, nil
}

func (f *capFixer) Apply(_ context.Context, _ string, _ string, _ contract.Target, c contract.FixSpec) (contract.PluginResponse, error) {
	f.got = c
	return contract.PluginResponse{}, errors.New("stop")
}

func openRevert(t *testing.T, partial bool, where string) contract.FixSpec {
	t.Helper()
	_, fg, _, _ := newProposer(t, nil)
	prop, _ := Build("inc-1", symptomA(targetRepo(t)), diagnosisA(0.93), nil, t0)
	prop.Change = contract.FixSpec{Plugin: "gitops", Op: "revert-change", Fields: map[string]any{}}
	prop.Where = where
	f := &capFixer{}
	_, _ = (&Opener{Forge: fg, Fixer: f, PartialRevert: partial}).Open(context.Background(), prop, BodyInput{})
	return f.got
}

// The fix surface reaches the plugin only when the switch is on, only for revert-change, and as field names.
func TestOpenerSendsFixSurfaceOnlyWhenPartialRevertIsOn(t *testing.T) {
	off := openRevert(t, false, "runtime_config")
	if _, ok := off.Fields[SurfaceField]; ok {
		t.Fatalf("surface sent with the switch off: %v", off.Fields)
	}
	on := openRevert(t, true, "runtime_config")
	s, _ := on.Fields[SurfaceField].(string)
	if !strings.Contains(s, "env") || strings.ContainsAny(s, "=:{}") {
		t.Fatalf("surface = %q", s)
	}
	if unknown := openRevert(t, true, "no_such_place"); unknown.Fields[SurfaceField] != nil {
		t.Fatalf("surface for an unknown place: %v", unknown.Fields)
	}
}
