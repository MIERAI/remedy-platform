package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// marker: a string whose presence in a scenario's result shows that new text reached the model (instead of a manual
// grep over result directories). -marker NAME=STRING, repeatable.
type marker struct{ Name, Text string }

type markerFlag []marker

func (m *markerFlag) String() string { return fmt.Sprint(*m) }

func (m *markerFlag) Set(v string) error {
	n, t, ok := strings.Cut(v, "=")
	if !ok || strings.TrimSpace(n) == "" || t == "" {
		return fmt.Errorf("want NAME=STRING, got %q", v)
	}
	for _, x := range *m {
		if x.Name == n {
			return fmt.Errorf("marker %q given twice", n)
		}
	}
	*m = append(*m, marker{strings.TrimSpace(n), t})
	return nil
}

// markerObs: one marker in one scenario of one run.
type markerObs struct {
	Hit    bool `json:"hit"`               // seen in the scenario's incidents.json
	AIRuns int  `json:"ai_runs,omitempty"` // state/ai-runs/*.json files of the scenario
	AIHit  int  `json:"ai_hit,omitempty"`  // of them, with the string in context_docs
}

// markerStat: one marker in one scenario over the valid runs of an arm.
type markerStat struct {
	Name       string `json:"marker"`
	Scenario   string `json:"scenario"`
	Runs       int    `json:"runs"` // valid runs with a result
	Hit        int    `json:"hit"`  // of them, incidents.json has the string
	AIRunsSeen int    `json:"ai_runs_seen,omitempty"`
	AIRunsHit  int    `json:"ai_runs_hit,omitempty"` // runs (of those with ai-runs files) where some file's context_docs has it
}

// containsText: s in b, as written or as it would appear inside a JSON string.
func containsText(b []byte, s string) bool {
	if bytes.Contains(b, []byte(s)) {
		return true
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(s) != nil {
		return false
	}
	e := bytes.TrimSpace(buf.Bytes())
	return len(e) > 2 && bytes.Contains(b, e[1:len(e)-1])
}

// applyMarkers fills Markers of every scored scenario row of one run directory. A scenario without a result, or an
// invalid run, has none (it is in no denominator).
func applyMarkers(dir string, rows []scenarioScore, ms []marker) {
	if len(ms) == 0 {
		return
	}
	for i := range rows {
		r := &rows[i]
		if r.Missing || r.Invalid != "" {
			continue
		}
		inc, _ := os.ReadFile(filepath.Join(dir, r.ID, "incidents.json"))
		files, _ := filepath.Glob(filepath.Join(dir, r.ID, "state", "ai-runs", "*.json"))
		docs := make([][]byte, 0, len(files))
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			var x struct {
				Docs json.RawMessage `json:"context_docs"`
			}
			if json.Unmarshal(b, &x) == nil {
				docs = append(docs, x.Docs)
			}
		}
		r.Markers = map[string]markerObs{}
		for _, m := range ms {
			o := markerObs{Hit: containsText(inc, m.Text), AIRuns: len(docs)}
			for _, d := range docs {
				if containsText(d, m.Text) {
					o.AIHit++
				}
			}
			r.Markers[m.Name] = o
		}
	}
}

// armMarkers: per scenario and marker, the number of valid runs with the string.
func armMarkers(a *arm, ms []marker) {
	a.Markers = nil
	var ids []string
	seen := map[string]bool{}
	for _, r := range a.Runs {
		for _, s := range r.Scenarios {
			if !seen[s.ID] {
				seen[s.ID] = true
				ids = append(ids, s.ID)
			}
		}
	}
	for _, id := range ids {
		for _, m := range ms {
			st := markerStat{Name: m.Name, Scenario: id}
			for _, r := range a.Runs {
				for _, s := range r.Scenarios {
					if s.ID != id || s.Missing || s.Invalid != "" {
						continue
					}
					st.Runs++
					o := s.Markers[m.Name]
					st.Hit += b2i(o.Hit)
					if o.AIRuns > 0 {
						st.AIRunsSeen++
						st.AIRunsHit += b2i(o.AIHit > 0)
					}
				}
			}
			a.Markers = append(a.Markers, st)
		}
	}
}
