package decide

import "github.com/MIERAI/remedy-platform/internal/contract"

// Kind: the outcome of Decide.
type Kind string

const (
	Keep       Kind = "keep"        // the category's action stands (template fix, platform fix, mitigation, L0 no-fix)
	ReportOnly Kind = "report-only" // a human acts: no fix; the report says what was found
	Revert     Kind = "revert"      // undo the repository change that introduced the fault (gitops revert-change)
	Suggest    Kind = "suggest"     // the model-filled fix goes into the report, not into a PR
)

// OpRevertChange: the gitops op that undoes the newest repository change of the target workload (the plugin finds
// the commit in the repository's history and refuses when it is not a clean, single-workload change).
const OpRevertChange = "revert-change"

// Decision: what the platform does.
type Decision struct {
	Kind Kind
	Fix  *contract.FixSpec // Revert: the platform-built fix
	// Suggest: the model-filled fix that was there goes into the report as a suggestion (Kind Suggest, or a Revert
	// that replaced it in suggest mode).
	Suggest bool
	// Policy: why the allow-list (Input.Allow) made the decision report-only ("" = it did not; English, for logs and
	// reasons).
	Policy string
	// BeyondCause: report-only because a revert of the commit would undo more than the cause
	// (action_policy.revert_only_cause), for the reason text.
	BeyondCause bool
}
