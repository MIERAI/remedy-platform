package knowledge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// PolicyVersion: the version of the knowledge_policy section (remedy.yaml) and of Policy.
const PolicyVersion = "remedy.knowledge-policy/v1"

// Policy: the thresholds of the knowledge loop (architecture v2 A4, design §7.6), as data. The platform computes what
// they give (remedy knowledge screen / stats); a status only changes through a merged PR.
//
//   - a candidate needs MinVerifiedCases verified source cases (resolved, cause check held, not a rollout cure) with
//     DistinctSignatures distinct feature signatures (CaseSignature);
//   - the screen allows MaxFalseFires conclusions on cases whose correct answer differs (look-alike, control, normal
//     cases and past correctly diagnosed incidents);
//   - a shadow entry would become active after PromoteConsecutive consecutive correct shadow verdicts (correct = the
//     verified cause, not the model's answer);
//   - an active entry goes back to shadow after ShadowFailures failed verifications; DemoteFailures failures among the
//     last Window verifications (shadow verdicts, for a shadow entry) demote it.
type Policy struct {
	MinVerifiedCases   int `json:"min_verified_cases"`
	DistinctSignatures int `json:"distinct_signatures"`
	MaxFalseFires      int `json:"max_false_fires"`
	PromoteConsecutive int `json:"promote_consecutive"`
	ShadowFailures     int `json:"shadow_failures"`
	DemoteFailures     int `json:"demote_failures"`
	Window             int `json:"window"`
}

// DefaultPolicy: 2 verified cases with 2 distinct signatures, 0 false fires, 3 consecutive correct shadow verdicts to
// promote, 1 failure → shadow, 2 of the last 5 → demoted (user decisions 2026-12-15).
var DefaultPolicy = Policy{MinVerifiedCases: 2, DistinctSignatures: 2, MaxFalseFires: 0, PromoteConsecutive: 3,
	ShadowFailures: 1, DemoteFailures: 2, Window: 5}

// Check: every threshold in range.
func (p Policy) Check() error {
	switch {
	case p.MinVerifiedCases < 1:
		return fmt.Errorf("knowledge_policy: candidate.min_verified_cases %d (want ≥ 1)", p.MinVerifiedCases)
	case p.DistinctSignatures < 1 || p.DistinctSignatures > p.MinVerifiedCases:
		return fmt.Errorf("knowledge_policy: candidate.distinct_signatures %d (want 1…min_verified_cases)", p.DistinctSignatures)
	case p.MaxFalseFires < 0:
		return fmt.Errorf("knowledge_policy: screen.max_false_fires %d (want ≥ 0)", p.MaxFalseFires)
	case p.PromoteConsecutive < 1:
		return fmt.Errorf("knowledge_policy: promote.consecutive_correct %d (want ≥ 1)", p.PromoteConsecutive)
	case p.ShadowFailures < 1:
		return fmt.Errorf("knowledge_policy: demote.shadow_failures %d (want ≥ 1)", p.ShadowFailures)
	case p.Window < 1:
		return fmt.Errorf("knowledge_policy: demote.window %d (want ≥ 1)", p.Window)
	case p.DemoteFailures < 1 || p.DemoteFailures > p.Window:
		return fmt.Errorf("knowledge_policy: demote.demoted_failures %d (want 1…window)", p.DemoteFailures)
	}
	return nil
}

// Ref: the policy's version and digest, recorded with every screening ("remedy.knowledge-policy/v1 sha256:…").
func (p Policy) Ref() string {
	b, _ := json.Marshal(p)
	h := sha256.Sum256(b)
	return PolicyVersion + " sha256:" + hex.EncodeToString(h[:8])
}
