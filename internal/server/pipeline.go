package server

// The diagnosis pipeline's configuration (architecture v2 §4, step A1): which stages run, in which order. The
// chaining itself is the kernel's (internal/pipeline); the engine runs it (internal/diagnose).

import (
	"fmt"

	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/pipeline"
	"github.com/MIERAI/remedy-platform/internal/recentcommit"
)

// PipelineConfig: remedy.yaml pipeline. Diagnose: the diagnosis stages in order, by name — rules, model, differential,
// dep_localization; each named stage must be configured (model: ai; the others: their own section). nil =
// today's order: rules, then the model when ai is configured, then the configured model-free stages (differential,
// dep_localization) — behind the model they run only when it crashed or hung.
//
//	pipeline: {diagnose: [rules, differential, dep_localization, model]}   # fast stages first, the model for what is left
//
// Arbitration (step A2): first (or unset) = the first conclusion wins, as before; conservative = the stages after the
// first conclusion run too and a differing conclusion makes the diagnosis a report-only conflict (a rules conclusion
// still ends the chain; the model runs after a conclusion only with ArbitrateModel).
//
//	pipeline: {arbitration: conservative}
type PipelineConfig struct {
	Diagnose       []string `yaml:"diagnose,omitempty"`
	Arbitration    string   `yaml:"arbitration,omitempty"`
	ArbitrateModel bool     `yaml:"arbitrate_model,omitempty"`
}

// arbitration: the configured arbitration (zero = first).
func (c *Config) arbitration() pipeline.Options {
	if c.Pipeline == nil {
		return pipeline.Options{}
	}
	return pipeline.Options{Mode: pipeline.Mode(c.Pipeline.Arbitration), ArbitrateModel: c.Pipeline.ArbitrateModel}
}

// diagnoseStages: the configured model-free stages, in their default order.
func (c *Config) diagnoseStages() []pipeline.Stage {
	fs, names := c.modelFreeStages(), c.modelFreeStageNames()
	out := make([]pipeline.Stage, len(fs))
	for i, f := range fs {
		out[i] = diagnose.FuncStage{N: names[i], F: f, Vocab: c.VocabOf()}
	}
	return out
}

// diagnosePipeline: the configured order (nil = the default).
func (c *Config) diagnosePipeline() []string {
	if c.Pipeline == nil || c.Pipeline.Diagnose == nil {
		return nil
	}
	return c.Pipeline.Diagnose
}

// pipelineStageNames: every stage name and whether this configuration has it.
func (c *Config) pipelineStageNames() map[string]bool {
	return map[string]bool{
		diagnose.StageRules:    true,
		diagnose.StageModel:    c.AI != nil,
		"differential":         c.differentialOn(),
		"dep_localization":     c.DepLocalization != nil,
		recentcommit.StageName: c.ActionPolicy.RevertRecentCommit,
	}
}

// checkPipeline: every named stage exists, is configured and is named once; the list is not empty.
func (c *Config) checkPipeline() error {
	order := c.diagnosePipeline()
	if c.Pipeline == nil {
		return nil
	}
	switch pipeline.Mode(c.Pipeline.Arbitration) {
	case "", pipeline.First:
		if c.Pipeline.ArbitrateModel {
			return fmt.Errorf("pipeline.arbitrate_model: only with arbitration: conservative")
		}
	case pipeline.Conservative:
	default:
		return fmt.Errorf("pipeline.arbitration: %q (want first or conservative)", c.Pipeline.Arbitration)
	}
	if c.Pipeline.Diagnose == nil && c.Pipeline.Arbitration != "" {
		return nil // the default order, arbitrated
	}
	if len(order) == 0 {
		return fmt.Errorf("pipeline.diagnose: at least one stage (or leave pipeline out for the default order)")
	}
	known, seen := c.pipelineStageNames(), map[string]bool{}
	for _, n := range order {
		on, ok := known[n]
		switch {
		case !ok:
			return fmt.Errorf("pipeline.diagnose: unknown stage %q (stages: rules, model, differential, dep_localization, recent_commit)", n)
		case !on:
			return fmt.Errorf("pipeline.diagnose: stage %q is not configured (model needs ai; recent_commit needs action_policy.revert_recent_commit; the others their own section)", n)
		case seen[n]:
			return fmt.Errorf("pipeline.diagnose: stage %q twice", n)
		}
		seen[n] = true
	}
	return nil
}
