package main

// Load a fault left behind (2026-12-12). A scenario that puts load on the cluster (order-burst-single-worker: 25
// orders a second into lane zoob) deletes it in its own cleanup, but a cancelled batch never gets there, and the reset
// only removed one such deployment by name ("spike"). The next resets and gates of lane zoob then found the order
// backlog growing (the worker takes about 10 a second): "order-freshness" burned for hours, three of eleven clusters
// sat unhealthy and the reset did not help. The baseline of the load namespace is the users' deployments (one per lane)
// and the black-box prober; every other deployment there was put by a fault.

import (
	"context"
	"log"
	"sort"
	"strings"
)

// loadBaseline: the deployments the load namespace has after `zoo.sh up` / `lanes`.
func loadBaseline(name string) bool {
	return name == "blackbox-exporter" || name == "users" || strings.HasPrefix(name, "users-")
}

// loadExtras: the names (without the "deployment.apps/" prefix) of kubectl's `-o name` list that are not baseline.
func loadExtras(out string) []string {
	var extra []string
	for _, l := range strings.Fields(out) {
		name := l[strings.LastIndex(l, "/")+1:]
		if name != "" && !loadBaseline(name) {
			extra = append(extra, name)
		}
	}
	sort.Strings(extra)
	return extra
}

func (r *runner) loadResidue(ctx context.Context) []string {
	out, err := r.kubectl(ctx, "-n", loadNS, "get", "deployments", "-o", "name")
	if err != nil {
		return nil
	}
	return loadExtras(out)
}

// sweepLoad: delete every deployment of the load namespace that is not the baseline's.
func (r *runner) sweepLoad(ctx context.Context) {
	for _, n := range r.loadResidue(ctx) {
		log.Printf("reset: deleting load deployment %s/%s (not part of the baseline)", loadNS, n)
		if _, err := r.kubectl(ctx, "-n", loadNS, "delete", "deployment", n, "--ignore-not-found"); err != nil {
			log.Printf("reset: %v", err)
		}
	}
}
