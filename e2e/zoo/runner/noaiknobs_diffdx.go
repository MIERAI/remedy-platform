package main

// diffdx: differential: {enabled: true} (internal/diffdx: trees of candidate causes evaluated over the symptom's facts;
// a report-only conclusion when exactly one candidate stays in, when no rule matched and no model is configured). The
// first of the model-free stages. Needs nothing else in the config. Only by name (not in on).
func init() {
	registerNoAIPart(noaiPart{name: "diffdx", key: "differential", line: "differential: {enabled: true}", order: 10})
}
