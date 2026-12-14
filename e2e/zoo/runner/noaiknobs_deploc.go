package main

import "fmt"

// deploc: dep_localization: {source: prometheus} (internal/deploc: the dependency graph from the repository, health
// from the Kubernetes API and Prometheus, the deepest unhealthy workload whose dependencies are healthy; a report-only
// conclusion naming it when no rule matched and no model is configured). Needs kube_state and workload_spec: true in
// the config (the zoo's has both). In on.
func init() {
	registerNoAIPart(noaiPart{name: "deploc", key: "dep_localization", line: "dep_localization: {source: prometheus}", order: 30, inOn: true,
		check: func(s string) error {
			if !noaiKubeStateRe.MatchString(s) || !noaiWorkloadSpecRe.MatchString(s) {
				return fmt.Errorf("the config needs kube_state and workload_spec: true")
			}
			return nil
		}})
}
