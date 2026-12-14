package verify

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// The workload health check is for root fixes: a mitigation is not checked (moved from verifycheck's
// TestHealthSkipsMitigationsAndNonWorkloads with the check itself).
func TestHealthSkipsMitigations(t *testing.T) {
	inc := incident()
	inc.Proposal.Track = contract.TrackMitigation
	if healthApplies(inc) {
		t.Fatal("mitigation checked")
	}
	if inc.Proposal.Track = ""; !healthApplies(inc) {
		t.Fatal("root fix not checked")
	}
}
