package axisrules

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/decide"
)

// TestWhereOfCommit: a commit's changed fields give a place only through a field one place alone has; fields several
// places have (resources, env, pod annotations), a whole container, another object or fields of two places give none.
func TestWhereOfCommit(t *testing.T) {
	for _, tc := range []struct {
		paths, others []string
		origin        bool
		want          decide.Where
	}{
		{paths: []string{"schedulingGates", "strategy"}, origin: true, want: decide.Scheduling},
		{paths: []string{"schedulingGates", "strategy"}, origin: false, want: ""}, // only Fixes.Origin's surface has it
		{paths: []string{"containers[web].resources.limits.memory", "schedulingGates", "strategy"}, origin: true, want: decide.Scheduling},
		{paths: []string{"schedulingGates", "template.metadata.annotations"}, origin: true, want: decide.Scheduling},
		{paths: []string{"containers[web].imagePullPolicy", "containers[web].resources.limits.memory"}, want: decide.Image},
		{paths: []string{"containers[web].imagePullPolicy", "schedulingGates"}, origin: true, want: ""}, // two places
		{paths: []string{"containers[worker].env"}, want: ""},                                           // several places
		{paths: []string{"containers[debug]", "shareProcessNamespace"}, want: ""},                       // a whole container fits every place
		{paths: []string{"containers[web].imagePullPolicy"}, others: []string{"Secret/x"}, want: ""},
		{paths: nil, want: ""},
	} {
		f := Facts{CommitPaths: tc.paths, CommitOthers: tc.others}.WithFixes(Fixes{Origin: tc.origin})
		if got := f.WhereOfCommit(); got != tc.want {
			t.Errorf("%v others %v origin %v: %q, want %q", tc.paths, tc.others, tc.origin, got, tc.want)
		}
	}
}
