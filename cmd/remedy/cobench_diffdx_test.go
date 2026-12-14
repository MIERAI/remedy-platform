package main

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/diffdx"
)

// Every candidate of the shipped trees maps to a benchmark root cause (the runner's table), except the CPU pair the
// workload tree lists only to abstain on.
func TestDiffdxBenchCauseCovers(t *testing.T) {
	set, err := diffdx.LoadBuiltin()
	if err != nil {
		t.Fatal(err)
	}
	abstainOnly := map[string]bool{"cpu_limit_load": true, "cpu_code_spin": true}
	for _, tr := range set.Trees {
		for _, c := range tr.Candidates {
			if abstainOnly[c.ID] {
				continue
			}
			if benchCause(&diffdx.Conclusion{Tree: tr.Name, Candidate: c.ID}) == "" {
				t.Errorf("%s/%s has no benchmark root cause", tr.Name, c.ID)
			}
		}
	}
	if culpritToBench("Namespace/-/ns") != "namespace/ns" || culpritToBench("Node/-/w1") != "node/w1" || culpritToBench("Service/ns/cart") != "app/cart" {
		t.Fatal("culprit format")
	}
}
