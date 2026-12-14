package server

// The diagnosis pipeline's configuration (architecture v2 §4, step A1): which stages run, in which order. The
// chaining itself is the kernel's (internal/pipeline); the engine runs it (internal/diagnose).

import (
	"fmt"

	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/pipeline"
)

// PipelineConfig: remedy.yaml pipeline. Diagnose: the diagnosis stages in order, by name — rules, model, differential,
// peer_diff, dep_localization; each named stage must be configured (model: ai; the others: their own section). nil =
// today's order: rules, then the model when ai is configured, then the configured model-free stages (differential,
// peer_diff, dep_localization) — behind the model they run only when it crashed or hung.
//
//	pipeline: {diagnose: [rules, differential, peer_diff, dep_localization, model]}   # fast stages first, the model for what is left
type PipelineConfig struct {
	Diagnose []string `yaml:"diagnose,omitempty"`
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
		diagnose.StageRules: true,
		diagnose.StageModel: c.AI != nil,
		"differential":      c.differentialOn(),
		"peer_diff":         c.peerDiffOn(),
		"dep_localization":  c.DepLocalization != nil,
	}
}

// checkPipeline: every named stage exists, is configured and is named once; the list is not empty.
func (c *Config) checkPipeline() error {
	order := c.diagnosePipeline()
	if c.Pipeline == nil {
		return nil
	}
	if len(order) == 0 {
		return fmt.Errorf("pipeline.diagnose: at least one stage (or leave pipeline out for the default order)")
	}
	known, seen := c.pipelineStageNames(), map[string]bool{}
	for _, n := range order {
		on, ok := known[n]
		switch {
		case !ok:
			return fmt.Errorf("pipeline.diagnose: unknown stage %q (stages: rules, model, differential, peer_diff, dep_localization)", n)
		case !on:
			return fmt.Errorf("pipeline.diagnose: stage %q is not configured (model needs ai; the others their own section)", n)
		case seen[n]:
			return fmt.Errorf("pipeline.diagnose: stage %q twice", n)
		}
		seen[n] = true
	}
	return nil
}
