package server

import (
	"context"
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/kubestate"
	"github.com/MIERAI/remedy-platform/internal/context/peerdiff"
	"github.com/MIERAI/remedy-platform/internal/contract"
)

// PeerDiffConfig: remedy.yaml peer_diff (design §6.26, context/peerdiff). Off by default (section absent or enabled
// false): nothing is wired and everything is byte for byte as before.
//
//	enabled     compare the target's unhealthy pods with their healthy peers (labels + document peer_diff), and let
//	            the rule engine conclude from a decisive single difference when no rule matched and no model is
//	            configured (a model-free stage, before dep_localization: resync of a
//	            live-edited object the repository declares; a node suspect, report-only). Needs kube_state (its
//	            read-only kubeconfig); workload_spec: true for the repository side (without it: evidence only).
//	namespaces  sibling namespaces running the same workloads, read for healthy peers only when the target's own
//	            namespace has none (at most 3).
type PeerDiffConfig struct {
	Enabled    bool     `yaml:"enabled,omitempty"`
	Namespaces []string `yaml:"namespaces,omitempty"`
}

func (c *Config) peerDiffOn() bool { return c.PeerDiff != nil && c.PeerDiff.Enabled }

func (c *Config) checkPeerDiff() error {
	if !c.peerDiffOn() {
		return nil
	}
	if c.KubeState == nil {
		return fmt.Errorf("peer_diff needs kube_state (its read-only kubeconfig)")
	}
	if len(c.PeerDiff.Namespaces) > peerdiff.MaxNamespaces {
		return fmt.Errorf("peer_diff.namespaces: at most %d", peerdiff.MaxNamespaces)
	}
	for _, ns := range c.PeerDiff.Namespaces {
		if !peerdiff.ValidNamespace(ns) {
			return fmt.Errorf("peer_diff.namespaces: %q is not a namespace name", ns)
		}
	}
	return nil
}

// peerDiffProvider: the context provider (nil when off), reading through kube_state's kubectl.
func (c *Config) peerDiffProvider(desired func(context.Context, contract.Symptom) ([]map[string]any, error)) *peerdiff.Provider {
	if !c.peerDiffOn() || c.KubeState == nil {
		return nil
	}
	ks := c.KubeState
	return &peerdiff.Provider{Desired: desired, Namespaces: c.PeerDiff.Namespaces,
		Get: kubestate.Kubectl{Bin: ks.Kubectl, Kubeconfig: c.Path(ks.Kubeconfig), Context: ks.Context, Timeout: time.Duration(ks.Timeout)}}
}

// peerDiffStage: the engine's model-free stage (nil when off); modelFreeStages orders it.
func (c *Config) peerDiffStage() func(contract.Symptom) (contract.Diagnosis, bool) {
	if !c.peerDiffOn() {
		return nil
	}
	return peerdiff.Stage(c.VocabOf())
}
