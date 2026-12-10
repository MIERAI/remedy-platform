package server

import (
	"fmt"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/ai"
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
	if len(msgs) > 0 {
		return fmt.Errorf("%s", strings.Join(msgs, "; "))
	}
	return nil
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
