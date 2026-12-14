package main

import "fmt"

// peerdiff: peer_diff: {enabled: true} (internal/context/peerdiff: the target's unhealthy pods vs their healthy peers;
// a resync of a live-edited object the repository declares, or a node suspect, when no rule matched and no model is
// configured). Needs kube_state; workload_spec: true for the repository side. Only by name (not in on).
func init() {
	registerNoAIPart(noaiPart{name: "peerdiff", key: "peer_diff", line: "peer_diff: {enabled: true}", order: 20,
		check: func(s string) error {
			if !noaiKubeStateRe.MatchString(s) {
				return fmt.Errorf("the config needs kube_state (peer_diff reads through it)")
			}
			return nil
		}})
}
