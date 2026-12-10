package server

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/decide"
)

// action_policy.tier lab starts only with all three of lab: true, data_class: synthetic and mode: pr; a component's
// data class is never wider than the instance's.
func TestPolicyTierNeedsLabSyntheticPR(t *testing.T) {
	const lab, syn, tier = "lab: true\n", "data_class: synthetic\n", "action_policy: {tier: lab}\n"
	for _, tc := range []struct {
		name, body, err string
		want            decide.Tier
	}{
		{"default when not set", "", "", decide.TierDefault},
		{"default when set", "action_policy: {tier: default}\n", "", decide.TierDefault},
		{"default tier in a lab", lab + syn, "", decide.TierDefault},
		{"lab with all three", "mode: pr\n" + lab + syn + tier, "", decide.TierLab},
		{"lab without lab: true", "mode: pr\n" + syn + tier, "lab: true", ""},
		{"lab without data_class", "mode: pr\n" + lab + tier, "data_class: synthetic (it is production)", ""},
		{"lab with personal data", "mode: pr\n" + lab + "data_class: personal\n" + tier, "data_class: synthetic (it is personal)", ""},
		{"lab with production data", "mode: pr\n" + lab + "data_class: production\n" + tier, "data_class: synthetic", ""},
		{"lab in report-only mode", "mode: report-only\nreports: r\n" + lab + syn + tier, `mode: pr (it is "report-only")`, ""},
		{"lab with nothing", "mode: report-only\nreports: r\n" + tier, "lab: true", ""},
		{"unknown tier", "action_policy: {tier: wide}\n", "default | lab", ""},
		{"unknown data class", "data_class: company\n", "synthetic | personal | production", ""},
		// component data class
		{"regression as wide as the instance", syn + "regression: {dir: f, data_class: synthetic}\n", "", decide.TierDefault},
		{"regression narrower", syn + "regression: {dir: f, data_class: personal}\n", "", decide.TierDefault},
		{"regression wider", "data_class: personal\nregression: {dir: f, data_class: synthetic}\n", "wider than the instance's data_class personal", ""},
		{"regression on production data", "data_class: production\nregression: {dir: f, data_class: personal}\n", "wider than the instance's data_class production", ""},
		{"regression takes the instance's class", "data_class: personal\nregression: {dir: f}\n", "", decide.TierDefault},
		{"no instance class: the component's own (as before)", "regression: {dir: f, data_class: synthetic}\n", "", decide.TierDefault},
		{"no class at all (as before)", "regression: {dir: f}\n", "regression.data_class", ""},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
			continue
		}
		if err == nil && c.PolicyTier() != tc.want {
			t.Errorf("%s: tier %q, want %q", tc.name, c.PolicyTier(), tc.want)
		}
	}
}

// The lab tier is logged at WARN on every build; the default tier says nothing.
func TestPolicyTierBuildLog(t *testing.T) {
	for _, tc := range []struct {
		body string
		warn bool
	}{
		{"", false},
		{"lab: true\ndata_class: synthetic\naction_policy: {tier: lab}\n", true},
	} {
		c, err := loadYAML(t, labBase+tc.body)
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		c.logPolicyTier(slog.New(slog.NewTextHandler(&b, nil)))
		if got := strings.Contains(b.String(), "level=WARN") && strings.Contains(b.String(), "LAB ONLY: action_policy.tier lab"); got != tc.warn {
			t.Errorf("%q: warn %v, log %q", tc.body, got, b.String())
		}
	}
}

// Every incident record carries the tier it was handled under (scoring picks its expected-action columns by it).
func TestIncidentRecordsPolicyTier(t *testing.T) {
	for _, tc := range []struct {
		tier decide.Tier
		want string
	}{{"", "default"}, {decide.TierDefault, "default"}, {decide.TierLab, "lab"}} {
		h := newHarness(t, Options{PolicyTier: tc.tier})
		h.fire("FactoryHotKeySkew", "FactoryHotKeyLockWait")
		h.once(t)
		if inc := h.only(t); inc.PolicyTier != tc.want {
			t.Errorf("tier %q: record says %q, want %q", tc.tier, inc.PolicyTier, tc.want)
		}
	}
}
