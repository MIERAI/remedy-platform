package toolreplay

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/port"
)

func load(t *testing.T) *Source {
	t.Helper()
	s, err := Load(filepath.Join("testdata", "case1"), "shop")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEval(t *testing.T) {
	s := load(t)
	cases := []struct{ expr, want string }{
		// argument order, alias and a false flag do not matter
		{`GetResources {"namespace":"shop","resource_type":"po","show_labels":false}`, "web-5d9c7-abcde 0/1 Pending"},
		// cluster-scoped kinds ignore the namespace
		{`GetResources {"resource_type":"nodes"}`, "node-a Ready"},
		{`DescribeResource {"resource_type":"pod","name":"web-5d9c7-abcde","namespace":"shop"}`, "node affinity"},
		{`DescribeResource {"resource_type":"pod","name":"nope","namespace":"shop"}`, "NotFound"},
		{`GetResources {"resource_type":"pods","namespace":"shop","name":"nope"}`, "NotFound"},
		{`GetResources {"resource_type":"services","namespace":"shop"}`, "No resources found in shop namespace."},
		{`GetResources {"resource_type":"pods","namespace":"shop","label_selector":"app=web"}`, "web-5d9c7-abcde"},
		{`CheckServiceConnectivity {"service_name":"db","port":"5432","namespace":"shop"}`, "succeeded"},
		{`CheckServiceConnectivity {"service_name":"web","port":80,"namespace":"shop"}`, "Connection failed"},
		{`GetAlerts`, "No active metric anomalies"},
		{`GetErrorLogs {"namespace":"shop","service_name":"web"}`, "No error logs found for web"},
		{`GetRecentLogs {"namespace":"shop","service_name":"web"}`, "From previous container logs:\ncrashed: OOM"},
		{`GetSourceCode {"app_name":"web","file_path":"main.go"}`, "package main"},
		{`GetSourceCode {"app_name":"web","file_path":"../../tool_cache.json"}`, "must exactly match"},
		{`GetSourceCode {"app_name":"..","file_path":"main.go"}`, "not recorded"},
	}
	for _, c := range cases {
		r, err := s.Query(context.Background(), port.Query{Expr: c.expr})
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		if !strings.Contains(r.Text, c.want) {
			t.Errorf("%s: got %q, want it to contain %q", c.expr, r.Text, c.want)
		}
	}
	// the label selector keeps only the matching rows
	r, _ := s.Eval(`GetResources {"resource_type":"pods","namespace":"shop","label_selector":"app=web"}`)
	if strings.Contains(r.Text, "db-0") {
		t.Errorf("selector leaked other rows: %q", r.Text)
	}
}

func TestGrep(t *testing.T) {
	s := load(t)
	r, err := s.Eval(`GetResources {"resource_type":"pods","namespace":"shop"} | grep Pending`)
	if err != nil || r.Value == nil || *r.Value != 1 || !strings.Contains(r.Text, "web-") {
		t.Fatalf("grep: %+v %v", r, err)
	}
	r, _ = s.Eval(`GetResources {"resource_type":"pods","namespace":"shop"} | grep CrashLoop`)
	if r.Value == nil || *r.Value != 0 {
		t.Fatalf("no match must give 0: %+v", r)
	}
	for _, bad := range []string{``, `GetResources {"resource_type":`, `GetAlerts | sort`, `Nope`, `GetResources {"resource_type":"pods","namespace":"shop"} | grep (`} {
		if _, err := s.Eval(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestTruncation(t *testing.T) {
	s := load(t)
	s.MaxText = 10
	r, _ := s.Eval(`GetResources {"resource_type":"pods","namespace":"shop"}`)
	if !strings.Contains(r.Text, "truncated") {
		t.Fatalf("want a truncation note: %q", r.Text)
	}
}

// TestNeverReadsMetadata: the answer file next to the cache is never part of any answer.
func TestNeverReadsMetadata(t *testing.T) {
	dir := t.TempDir()
	b, _ := os.ReadFile(filepath.Join("testdata", "case1", "tool_cache.json"))
	_ = os.WriteFile(filepath.Join(dir, "tool_cache.json"), b, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(`{"result":{"root_cause":"SECRET-ANSWER"}}`), 0o644)
	s, err := Load(dir, "shop")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []string{`GetSourceCode {"app_name":"web","file_path":"../metadata.json"}`, `GetAppYAML {"app_name":"../metadata.json"}`} {
		r, _ := s.Eval(e)
		if strings.Contains(r.Text, "SECRET-ANSWER") {
			t.Fatalf("%s leaked the answer", e)
		}
	}
}

// TestRecordedCase (REMEDY_TOOLREPLAY_CASE=<case dir>): every recorded string output is answered verbatim by the
// expression built from its key.
func TestRecordedCase(t *testing.T) {
	dir := os.Getenv("REMEDY_TOOLREPLAY_CASE")
	if dir == "" {
		t.Skip("set REMEDY_TOOLREPLAY_CASE to a case directory")
	}
	s, err := Load(dir, os.Getenv("REMEDY_TOOLREPLAY_NS"))
	if err != nil {
		t.Fatal(err)
	}
	s.MaxText = 1 << 30
	raw, _ := os.ReadFile(filepath.Join(dir, "tool_cache.json"))
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	checked, miss := 0, 0
	for k, v := range m {
		tool, args, ok := strings.Cut(k, ":")
		var want string
		if !ok || json.Unmarshal(v, &want) != nil || strings.TrimSpace(want) == "" {
			continue
		}
		if tool == "GetErrorLogs" || strings.Contains(args, `"label_selector"`) {
			continue // rendered / filtered by the tool
		}
		var a map[string]any
		if json.Unmarshal([]byte(args), &a) != nil {
			continue
		}
		if rt, ok := a["resource_type"].(string); ok && resourceAliases[strings.ToLower(rt)] == "" {
			continue // a kind the benchmark's own replay does not serve either
		}
		if _, ok := a["output"]; ok {
			delete(a, "output")
			a["output_yaml"] = true
		}
		ab, _ := json.Marshal(a)
		r, err := s.Eval(tool + " " + string(ab))
		checked++
		if err != nil || r.Text != want {
			miss++
			if miss <= 5 {
				t.Errorf("%s: err=%v got %.80q", k, err, r.Text)
			}
		}
	}
	t.Logf("checked %d recorded outputs, %d differ", checked, miss)
}

// TestNodeReader: the platform-side node reads answer from the recording and are not counted as the model's calls.
func TestNodeReader(t *testing.T) {
	s, err := Load(filepath.Join("testdata", "case1"), "shop")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.NodeRows()
	if err != nil || len(rows) != 1 || rows[0].Name != "node-a" || rows[0].Status != "Ready" {
		t.Fatalf("rows %v %v", rows, err)
	}
	out, err := s.NodeServiceStatus("node-a", "kubelet")
	if err != nil || !strings.Contains(out, "not available") {
		t.Fatalf("status %q %v", out, err)
	}
	if len(s.Calls) != 0 {
		t.Fatalf("platform reads counted as calls: %v", s.Calls)
	}
}

// grep reads what the output means, not its layout; a claim that is false stays false.
func TestGrepSemantics(t *testing.T) {
	alerts := `{
  "alerts": [
    {"evidence": ["NETWORK_QUALITY_DEGRADED [TCP Retransmission] | x"], "name": "node-a", "type": "Node"},
    {"evidence": ["LATENCY_DEGRADATION [Slow Response] | y"], "name": "svc-b", "type": "Service"}
  ],
  "status": "has_anomalies"
}`
	describe := "    Readiness:  http-get http://:3550/ delay=5s\n      cpu:         5\n"
	cases := []struct {
		out, pat string
		want     int
	}{
		{describe, `Readiness: http-get http://:3550/`, 1},                   // blank space
		{describe, `"cpu: 5"`, 1},                                            // quotes and blank space
		{describe, `cpu: 6`, 0},                                              // false stays false
		{describe, `Liveness`, 0},                                            //
		{"No error logs found for svc-b in shop namespace.", `(?i)error`, 0}, // nothing found
		{"No resources found in shop namespace.", `(?i)shop`, 0},
		{"No resources found in shop namespace.", `No resources found`, 1}, // the answer itself
		{"No resources found in shop namespace.", `(?i)found in shop`, 1},
		{"No resources found in shop namespace.", `No matching pods`, 0}, // false stays false
		{"error: something\nNo resources found", `(?i)error`, 1},         // not a nothing-found answer
		{alerts, `(?i)NETWORK_QUALITY_DEGRADED.*node-a`, 1},              // one record, two fields
		{alerts, `(?i)NETWORK_QUALITY_DEGRADED.*svc-b`, 0},               // two records do not join
		{alerts, `(?i)status`, 1},                                        // a line match wins: no record pass
	}
	for _, c := range cases {
		re := regexp.MustCompile(unquote(c.pat))
		var ws *regexp.Regexp
		if w := collapseWS(unquote(c.pat)); w != unquote(c.pat) {
			ws = regexp.MustCompile(w)
		}
		if got := grepLines(c.out, re, ws); len(got) != c.want {
			t.Errorf("%q on %q: got %d lines %q, want %d", c.pat, c.out, len(got), got, c.want)
		}
	}
}
