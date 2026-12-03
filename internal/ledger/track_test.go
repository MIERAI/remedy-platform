package ledger

import (
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// One incident, two tracks: the mitigation's outcome has its own file, branch and label key.
func TestMitigationTrackKeys(t *testing.T) {
	at := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	root := contract.Outcome{Incident: "inc-1", State: contract.OutcomeRejected, At: at}
	mit := contract.Outcome{Incident: "inc-1", State: contract.OutcomeRejected, Track: contract.TrackMitigation, At: at}
	if OutcomePath(root) == OutcomePath(mit) || Branch(root) == Branch(mit) {
		t.Fatalf("%s %s", OutcomePath(mit), Branch(mit))
	}
	if OutcomePath(mit) != "outcomes/2026/inc-1.mitigation.json" || Branch(mit) != "remedy/ledger-inc-1.mitigation-rejected" {
		t.Fatalf("%s %s", OutcomePath(mit), Branch(mit))
	}
	if incidentOf(Branch(mit)) != "inc-1.mitigation" || incidentOf(Branch(root)) != "inc-1" {
		t.Fatal(incidentOf(Branch(mit)))
	}
	entries := []Entry{{Outcome: mit, Path: OutcomePath(mit)}, {Outcome: root, Path: OutcomePath(root)}}
	if e, ok := Find(entries, "inc-1"); !ok || e.Outcome.Track != "" {
		t.Fatalf("%+v", e)
	}
	if e, ok := Find(entries, "inc-1.mitigation"); !ok || e.Outcome.Track != contract.TrackMitigation {
		t.Fatalf("%+v", e)
	}
}
