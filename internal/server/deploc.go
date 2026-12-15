package server

import (
	"fmt"

	"github.com/MIERAI/remedy-platform/internal/context/recentchange"
	"github.com/MIERAI/remedy-platform/internal/context/workloadspec"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/deploc"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// The dep_localization block (internal/deploc): the only glue between the server and the package — its check, its
// context provider and its model-free stage. Absent = none of the three exists.

func (c *Config) checkDepLoc() error {
	x := c.DepLocalization
	if x == nil {
		return nil
	}
	if err := x.Check(c.KubeState != nil, c.WorkloadSpec); err != nil {
		return err
	}
	if x.Source != "" {
		if _, ok := c.Sources[x.Source]; !ok {
			return fmt.Errorf("dep_localization.source %q is not a source", x.Source)
		}
	}
	return nil
}

// depLocProvider: the context provider (nil without the block or without a forge).
func (c *Config) depLocProvider(forge workloadspec.Checkouter, live deploc.Getter, proms map[string]*prometheus.Source, rc *recentchange.Provider) *deploc.Provider {
	x := c.DepLocalization
	if x == nil || forge == nil || live == nil {
		return nil
	}
	p := &deploc.Provider{Forge: forge, Live: live, Changes: rc, MaxDepth: x.MaxDepth, MaxNodes: x.MaxNodes}
	if x.Source != "" && proms[x.Source] != nil {
		p.Prom = proms[x.Source]
	}
	return p
}

// depLocStage: the diagnosis engine's model-free stage (nil without the block).
func (c *Config) depLocStage() func(contract.Symptom) (contract.Diagnosis, bool) {
	x := c.DepLocalization
	if x == nil {
		return nil
	}
	return deploc.Stage{Vocab: c.VocabOf(), Where: x.Where, Fixes: c.FixesOf()}.Conclude
}

// modelFreeStages: the engine's model-free stages in order (nil when none is configured).
func (c *Config) modelFreeStages() []func(contract.Symptom) (contract.Diagnosis, bool) {
	var out []func(contract.Symptom) (contract.Diagnosis, bool)
	if st := c.differentialStage(); st != nil { // differential.go: first
		out = append(out, st)
	}
	if st := c.peerDiffStage(); st != nil { // peerdiff.go: before deploc (diffdx, peerdiff, deploc)
		out = append(out, st)
	}
	if st := c.depLocStage(); st != nil {
		out = append(out, st)
	}
	return out
}
