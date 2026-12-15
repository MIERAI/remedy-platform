package server

import (
	"fmt"
	"log/slog"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diffdx"
)

// DifferentialConfig: remedy.yaml differential — the model-free differential diagnosis stage (internal/diffdx): when
// no rule matched and no model is configured, trees of candidate causes are evaluated over the symptom's facts and a
// conclusion is named only when exactly one candidate stays in. Its conclusions are report-only. The first of the
// model-free stages (differential, peer_diff, dep_localization). Off by default (section absent or enabled false):
// nothing is wired and everything is byte for byte as before.
//
//	differential: {enabled: true}                 # the trees shipped with the platform
//	differential: {enabled: true, trees: DIR}     # the trees of a directory instead
type DifferentialConfig struct {
	Enabled bool   `yaml:"enabled"`
	Trees   string `yaml:"trees,omitempty"`
}

func (c *Config) differentialOn() bool { return c.Differential != nil && c.Differential.Enabled }

func (c *Config) differentialTrees() (*diffdx.Set, error) {
	if c.Differential.Trees == "" {
		return diffdx.LoadBuiltin()
	}
	return diffdx.LoadDir(c.Path(c.Differential.Trees))
}

// checkDifferential: the trees load and compile at config time (a broken tree is a configuration error, not a silent
// abstention).
func (c *Config) checkDifferential() error {
	if !c.differentialOn() {
		return nil
	}
	if _, err := c.differentialTrees(); err != nil {
		return fmt.Errorf("differential: %w", err)
	}
	return nil
}

// differentialStage: the engine's model-free stage (nil when off); modelFreeStages orders it first.
func (c *Config) differentialStage() func(contract.Symptom) (contract.Diagnosis, bool) {
	if !c.differentialOn() {
		return nil
	}
	set, err := c.differentialTrees()
	if err != nil { // checked at load; a tree directory changed since then leaves the stage off
		slog.Warn("differential: trees", "err", err)
		return nil
	}
	active, shadow, entries := c.treesByStatus(set) // knowledge.go: all of set, nil, nil unless knowledge_runtime.shadow
	f := (&diffdx.Stage{Trees: active, Vocab: c.VocabOf()}).Func()
	if shadow == nil {
		return f
	}
	sf := (&diffdx.Stage{Trees: shadow, Vocab: c.VocabOf()}).Func()
	return func(s contract.Symptom) (contract.Diagnosis, bool) {
		d, ok := f(s)
		if sd, sok := sf(s); sok { // the shadow trees on their own: what they would have concluded
			d.Shadow = append(d.Shadow, contract.ShadowOf(entries.EntryOf(sd), sd))
		}
		return d, ok
	}
}
