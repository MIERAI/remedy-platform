// Package discriminate: the look-alike fault checklists, one source for every use. The platform embeds them as the
// built-in checklist of the domain experts (internal/server, domain.checklist unset); configurations, the zoo runner
// and the evaluation read the file by its path (eval/discriminate/k8s-lookalike.yaml).
package discriminate

import _ "embed"

// Lookalike: k8s-lookalike.yaml, the Kubernetes look-alike checklists (internal/ai.ParseDiscrimination).
//
//go:embed k8s-lookalike.yaml
var Lookalike []byte

// LookalikeName: the file name of Lookalike (the source the knowledge view shows: builtin:<name>).
const LookalikeName = "k8s-lookalike.yaml"
