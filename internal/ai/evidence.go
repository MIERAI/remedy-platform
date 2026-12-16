package ai

import (
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Evidence trace: a record, in the AI run (ai.runs_dir), of which context documents went into the prompt and which of
// them the model mentioned. It only observes: it never changes the prompt, the number of model calls or the
// conclusion, and it keeps names and lengths only (never the text of a document, which may hold sensitive data).

// ContextDoc: one context document of the prompt (a "doc:<name>" block, or the "tried" block).
type ContextDoc struct {
	// Name: the key the document has in the prompt ("workload_spec" for the annotation remedy.workload_spec).
	Name string `json:"name"`
	// Chars: its length in characters as the model saw it (after sanitizing).
	Chars int `json:"chars"`
	// Truncated: the text carries a cut marker of the platform ("…" at the end of a line, "+N more", "left out)").
	// A heuristic on the text, not a flag from the provider: application text that ends in "…" counts too.
	Truncated bool `json:"truncated,omitempty"`
	// RemovedLines: lines the sanitizer removed from it (the lines themselves are in Run.Removed).
	RemovedLines int `json:"removed_lines,omitempty"`
}

// DocMarkers: the context documents the platform knows, each with stable phrases that its text starts a line with
// (the first line of the provider's text, or a tag of its findings). A model that mentions a document by name or by
// one of these phrases is counted as having cited it. Keep the names in sync with server.AlertDocs (a test checks).
var DocMarkers = map[string][]string{
	"alert":             {"starts_at:", "eval_at:"},
	"alert_rule":        {"The alerting rule(s) behind this alert"},
	"recent_change":     {"repository: commit"},
	"workload_spec":     {"Desired state of the target from its gitops repository"},
	"load":              {"Request rate of"},
	"probes":            {"Kubelet probe results of"},
	"logs":              {"Recent log lines of"},
	"siblings":          {"Other workloads in namespace"},
	"external_actors":   {"Objects that act on namespace"},
	"node_components":   {"Node and control-plane components"},
	"k8s_state":         {"Kubernetes API state of namespace", "Drift:"},
	"workload_activity": {"Work done by"},
	"db_state":          {"Database internals near", "remedy_pg_lock_wait_seconds", "remedy_pg_long_tx_seconds"},
	"traces":            {"Traces of"},
	"dependencies":      {"Dependency graph of"},
	"peer_diff":         {"Peer diff:"},
	"tried":             {"Fixes already tried"},
}

// truncMarkRe: the cut markers the platform's providers write ("…" ends a cut line, "+N more", "N more … left out").
var truncMarkRe = regexp.MustCompile(`(?m)(…[ \t]*$|^[ \t]*\(?\+?\d+ more\b|^[ \t]*… \+\d+ more|\bleft out\)[ \t]*$)`)

// prefixedNameRe: "remedy.<name>" or "doc:<name>" in the model's text.
var prefixedNameRe = regexp.MustCompile(`(?:remedy\.|doc:)([a-z][a-z0-9_]*)`)

// noteDoc records one document of the prompt. text is the document as given; what the model sees is its sanitized form.
func (st *runState) noteDoc(name, text string) {
	if st.d.NoEvidenceTrace {
		return
	}
	clean, removed := SanitizeText(text)
	st.run.ContextDocs = append(st.run.ContextDocs, ContextDoc{
		Name: name, Chars: utf8.RuneCountInString(clean), Truncated: truncMarkRe.MatchString(clean), RemovedLines: len(removed),
	})
	if name == "alert" {
		st.run.PromptLabels = countSection(clean, "labels")
	}
}

// countSection: the entries ("  key=value" lines) under a "<title>:" line of the alert document (AlertDocs).
func countSection(doc, title string) int {
	n, in := 0, false
	for _, l := range strings.Split(doc, "\n") {
		switch {
		case l == title+":":
			in = true
		case in && strings.HasPrefix(l, "  "):
			n++
		default:
			in = false
		}
	}
	return n
}

// noteCited records which documents a reply of the model mentions (CitedDocs). Matching is deterministic string
// matching: a document counts when its name appears as a whole token (names with an underscore), or with the prefix
// remedy. / doc: (any name), or when one of its DocMarkers appears. A name found that is not a known document is
// recorded as written. A match means the name was mentioned; it says nothing about whether the reasoning is right.
func (st *runState) noteCited(text string) {
	if st.d.NoEvidenceTrace || text == "" {
		return
	}
	if st.cited == nil {
		st.cited = map[string]bool{}
	}
	for _, n := range citedIn(text) {
		st.cited[n] = true
	}
}

func citedIn(text string) []string {
	found := map[string]bool{}
	for name, marks := range DocMarkers {
		if strings.Contains(name, "_") && hasToken(text, name) {
			found[name] = true
		}
		for _, m := range marks {
			if strings.Contains(text, m) {
				found[name] = true
			}
		}
	}
	for _, m := range prefixedNameRe.FindAllStringSubmatchIndex(text, -1) {
		if end := m[1]; end < len(text) && (text[end] == '/' || text[end] == '.') {
			continue // remedy.io/resync, remedy.example.org: not a document name
		}
		found[text[m[2]:m[3]]] = true
	}
	out := make([]string, 0, len(found))
	for n := range found {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// hasToken: name occurs in text not glued to other identifier characters.
func hasToken(text, name string) bool {
	isID := func(b byte) bool {
		return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
	}
	for i := 0; ; {
		j := strings.Index(text[i:], name)
		if j < 0 {
			return false
		}
		s, e := i+j, i+j+len(name)
		if (s == 0 || !isID(text[s-1])) && (e == len(text) || !isID(text[e])) {
			return true
		}
		i = s + 1
	}
}

// citedList: the documents mentioned so far, sorted.
func (st *runState) citedList() []string {
	if len(st.cited) == 0 {
		return nil
	}
	out := make([]string, 0, len(st.cited))
	for n := range st.cited {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
