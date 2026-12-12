package main

// Observed tool trace (design 13.2): what the live diagnosis actually asked and what it was shown, kept apart from the
// snapshot (everything that could be asked). Taken from the AI run records of a live scenario when fixtures are made; it
// tells apart: evidence in the snapshot the original model never read, a read that failed, a read that was not used, and
// (in a replay) evidence a new model found that the original missed.
//
// The records hold the model's replies and the platform's answers as shown to it (not timestamps of each call), so a call
// has no time here; its order, its source, its arguments and its result (with a hash) are exact.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

const traceSchema = "zoo-trace/v1"

type TraceCall struct {
	CallID         string `json:"call_id"` // run<i>-t<turn>-q<k>
	Run            string `json:"run"`     // the AI run record (file)
	Turn           int    `json:"turn"`
	Tool           string `json:"tool"` // the source: prometheus | logs | kube | pg | ...
	ArgsRaw        string `json:"args_raw"`
	ArgsNormalized string `json:"args_normalized"`
	At             string `json:"at,omitempty"`
	Result         string `json:"result"`
	ResultSHA256   string `json:"result_sha256"`
	IsError        bool   `json:"is_error"`
}

type ObservedTrace struct {
	Schema    string      `json:"schema"`
	Scenario  string      `json:"scenario"`
	SourceRun string      `json:"source_run"`
	Calls     []TraceCall `json:"calls"`
	SHA256    string      `json:"sha256"` // over the calls
}

// observedTrace reads <scenarioDir>/state/ai-runs/*.json. nil when there are none.
func observedTrace(scenarioDir, scenario, sourceRun string) *ObservedTrace {
	files, _ := filepath.Glob(filepath.Join(scenarioDir, "state", "ai-runs", "*.json"))
	if len(files) == 0 {
		return nil
	}
	t := &ObservedTrace{Schema: traceSchema, Scenario: scenario, SourceRun: sourceRun}
	for ri, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var rec struct {
			Transcript []struct {
				Reply    string   `json:"reply"`
				Feedback []string `json:"feedback"`
			} `json:"transcript"`
		}
		if json.Unmarshal(b, &rec) != nil {
			continue
		}
		for ti, turn := range rec.Transcript {
			var rep struct {
				Action  string                              `json:"action"`
				Source  string                              `json:"source"`
				Expr    string                              `json:"expr"`
				Queries []struct{ Source, Expr, At string } `json:"queries"`
			}
			if json.Unmarshal([]byte(turn.Reply), &rep) != nil || rep.Action != "query" {
				continue
			}
			qs := rep.Queries
			if rep.Expr != "" {
				qs = append([]struct{ Source, Expr, At string }{{rep.Source, rep.Expr, ""}}, qs...)
			}
			// the platform answers each executed query with "<expr> → <result>"; other feedback lines are its own messages
			var answers []string
			for _, fb := range turn.Feedback {
				if strings.Contains(fb, " → ") {
					answers = append(answers, fb)
				}
			}
			for k, q := range qs {
				c := TraceCall{CallID: "run" + itoa(ri) + "-t" + itoa(ti+1) + "-q" + itoa(k), Run: filepath.Base(f), Turn: ti + 1, Tool: q.Source,
					ArgsRaw: q.Expr, ArgsNormalized: strings.TrimSpace(q.Expr), At: q.At}
				if k < len(answers) {
					c.Result = answers[k][strings.Index(answers[k], " → ")+len(" → "):]
					c.IsError = strings.HasPrefix(c.Result, "error:")
				} else {
					c.Result, c.IsError = "(not run: the query budget or the turn ended first)", true
				}
				c.ResultSHA256 = sha([]byte(c.Result))
				t.Calls = append(t.Calls, c)
			}
		}
	}
	b, _ := json.Marshal(t.Calls)
	t.SHA256 = sha(b)
	return t
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }
