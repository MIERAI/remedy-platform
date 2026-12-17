package server

import (
	"fmt"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/propose"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// PR scope configuration (NEXT.md 15): per-category default verify specs (verify.defaults) and the
// propose switches. Kept apart from the rest of the config so the sections merge independently.

// ProposeConfig: remedy.yaml `propose:`.
type ProposeConfig struct {
	// Issues: code-level (L3 / L4) conclusions carry their issue draft in the report (default true).
	// false = report-only without a draft. They never become PRs either way.
	Issues *bool `yaml:"issues,omitempty"`
	// PartialRevert: a gitops revert-change undoes only the commit's changes inside the conclusion's fix surface and keeps
	// the rest (falls back to the whole commit when they cannot be told apart). Default false.
	PartialRevert bool `yaml:"partial_revert,omitempty"`
}

// VerifyFallback: remedy.yaml `verify.fallback:` (2026-12-17, default off). A proposal whose diagnosis has no verify
// and none of whose categories (axisrules.VerifyCategories) has a verify.defaults entry gets the generic check instead
// of being report-only: the alert that triggered it stops firing (verify.TriggerQuery == 0), held for hold, within
// within. Only for alert-born symptoms of a Kubernetes workload; resolved also needs the workload healthy, so the
// block requires verify.trigger with verify.workload_health on. The fix's own cause checks (revert_cause, the drift
// check of a resync) apply as always.
type VerifyFallback struct {
	Source string `yaml:"source"`         // the source that answers ALERTS (required)
	Within string `yaml:"within"`         // required, like a verify spec's
	Hold   string `yaml:"hold,omitempty"` // default: the verifier's (1h)
}

// spec: the fallback as the proposer takes it (nil when off).
func (f *VerifyFallback) spec() *contract.VerifySpec {
	if f == nil {
		return nil
	}
	return &contract.VerifySpec{Source: f.Source, Within: f.Within, Hold: f.Hold}
}

// fallbackProbe: a query of the shape the fallback expands to, for the load-time check of the block.
const fallbackProbe = `max(ALERTS{alertname="x",alertstate="firing"}) or vector(0)`

// IssuesOn: propose.issues, default true.
func (p ProposeConfig) IssuesOn() bool { return p.Issues == nil || *p.Issues }

// checkScope lints verify.defaults like rule verify specs: known category, required fields, expect
// syntax, template variables, within > hold + query window.
func (c *Config) checkScope() error {
	cats := make([]string, 0, len(c.Verify.Defaults))
	for k := range c.Verify.Defaults {
		cats = append(cats, k)
	}
	sort.Strings(cats)
	var msgs []string
	for _, cat := range cats {
		if _, ok := ai.LayerOf(cat); !ok {
			msgs = append(msgs, fmt.Sprintf("verify.defaults.%s: unknown category (known: %s)", cat, strings.Join(ai.CategoryNames(), ", ")))
			continue
		}
		v := c.Verify.Defaults[cat]
		for _, err := range rule.VerifyErrors(v) {
			msgs = append(msgs, fmt.Sprintf("verify.defaults.%s: %v", cat, err))
		}
		if _, ok := c.Sources[v.Source]; v.Source != "" && !ok {
			msgs = append(msgs, fmt.Sprintf("verify.defaults.%s: source %q is not a source", cat, v.Source))
		}
		if cs := v.Cause; cs != nil && cs.Source != "" {
			if _, ok := c.Sources[cs.Source]; !ok {
				msgs = append(msgs, fmt.Sprintf("verify.defaults.%s: cause source %q is not a source", cat, cs.Source))
			}
		}
	}
	msgs = append(msgs, c.checkMitigationDefaults()...)
	msgs = append(msgs, c.checkFallback()...)
	if len(msgs) > 0 {
		return fmt.Errorf("%s", strings.Join(msgs, "; "))
	}
	return nil
}

// checkFallback lints verify.fallback: a source that exists, within / hold like a verify spec's, and the workload
// health check on (without it the generic check would be the alert alone, which a wrong fix that silences a secondary
// alert passes: design §6.3, 12-03 run-1).
func (c *Config) checkFallback() []string {
	f := c.Verify.Fallback
	if f == nil {
		return nil
	}
	var msgs []string
	v := contract.VerifySpec{Source: f.Source, Query: fallbackProbe, Expect: "== 0", Within: f.Within, Hold: f.Hold}
	for _, err := range rule.VerifyErrors(v) {
		msgs = append(msgs, fmt.Sprintf("verify.fallback: %v", err))
	}
	if _, ok := c.Sources[f.Source]; f.Source != "" && !ok {
		msgs = append(msgs, fmt.Sprintf("verify.fallback: source %q is not a source", f.Source))
	}
	if !c.Verify.Trigger || !c.Verify.HealthOn() {
		msgs = append(msgs, "verify.fallback: needs verify.trigger: true with verify.workload_health on (the generic check is the alert stopping and the workload healthy)")
	}
	return msgs
}

// checkMitigationDefaults lints verify.mitigation: keys are mitigation op names or "*"; specs are
// checked with the short mitigation window filled in (propose.MitigationVerify does the same).
func (c *Config) checkMitigationDefaults() []string {
	ops := map[string]bool{"*": true}
	for _, po := range ai.MitigationOps() {
		_, op, _ := strings.Cut(po, "/")
		ops[op] = true
	}
	keys := make([]string, 0, len(c.Verify.Mitigation))
	for k := range c.Verify.Mitigation {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var msgs []string
	for _, k := range keys {
		if !ops[k] {
			msgs = append(msgs, fmt.Sprintf("verify.mitigation.%s: not a mitigation op (%s)", k, strings.Join(ai.MitigationOps(), ", ")))
			continue
		}
		v := propose.WithMitigationWindow(c.Verify.Mitigation[k])
		for _, err := range rule.VerifyErrors(v) {
			msgs = append(msgs, fmt.Sprintf("verify.mitigation.%s: %v", k, err))
		}
		if _, ok := c.Sources[v.Source]; v.Source != "" && !ok {
			msgs = append(msgs, fmt.Sprintf("verify.mitigation.%s: source %q is not a source", k, v.Source))
		}
	}
	return msgs
}
