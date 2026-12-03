// Package contracts embeds the JSON Schemas (draft 2020-12) of the versioned contracts. They mirror
// internal/contract; schema_test.go keeps property names and required fields in sync with the structs.
package contracts

import "embed"

// FS holds <name>.schema.json for symptom, diagnosis, proposal, outcome, case, rule and plugin.
//
//go:embed *.schema.json
var FS embed.FS
