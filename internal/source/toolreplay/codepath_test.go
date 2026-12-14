package toolreplay

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// codeCase: a case directory with two listed files of one service (one long) and one file that is not listed.
func codeCase(t *testing.T) *Source {
	t.Helper()
	dir := t.TempDir()
	cache := `{"ListCodeFiles:{\"app_name\":\"web\"}": {"service":"web","files":[{"path":"main.go","description":"entry"},{"path":"h/handlers.go","description":"handlers"}]}}`
	if err := os.WriteFile(filepath.Join(dir, "tool_cache.json"), []byte(cache), 0o644); err != nil {
		t.Fatal(err)
	}
	var long strings.Builder
	long.WriteString("package h\n")
	for i := 2; i <= 400; i++ {
		fmt.Fprintf(&long, "// filler line %d of the handlers file\n", i)
	}
	long.WriteString("func Checkout() { for { if spin() { break } } }\n") // line 401
	for rel, body := range map[string]string{
		"code/web/main.go":       "package main\n\nfunc main() {}\n",
		"code/web/h/handlers.go": long.String(),
		"code/web/unlisted.go":   "package main // unlisted\n",
		"metadata.json":          `{"result":{"root_cause":"SECRET-ANSWER"}}`,
	} {
		f := filepath.Join(dir, rel)
		_ = os.MkdirAll(filepath.Dir(f), 0o755)
		if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Load(dir, "shop")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestCodePathOff: with the switch off, GetSourceCode and the query help are exactly as before.
func TestCodePathOff(t *testing.T) {
	s := codeCase(t)
	r, _ := s.Eval(`GetSourceCode {"app_name":"web","file_path":"main.go"}`)
	if r.Text != "package main\n\nfunc main() {}\n" {
		t.Fatalf("off: want the file verbatim, got %q", r.Text)
	}
	if _, err := s.Eval(`GetSourceCode {"app_name":"web"}`); err == nil {
		t.Fatal("off: GetSourceCode without file_path must stay an error")
	}
	r, _ = s.Eval(`GetSourceCode {"app_name":"web","file_path":"h/handlers.go","start_line":300}`)
	if !strings.HasPrefix(r.Text, "package h\n") {
		t.Fatalf("off: start_line must be ignored, got %.40q", r.Text)
	}
	if strings.Contains(s.QueryLanguage(), "CODE DEFECT OR RESOURCE") || s.QueryLanguage() != queryLanguage {
		t.Fatal("off: query help changed")
	}
}

func TestCodePathOn(t *testing.T) {
	s := codeCase(t)
	s.CodePath = true
	if !strings.Contains(s.QueryLanguage(), "CODE DEFECT OR RESOURCE") || !strings.HasPrefix(s.QueryLanguage(), queryLanguage) {
		t.Fatal("on: help section missing")
	}
	// numbered lines
	r, _ := s.Eval(`GetSourceCode {"app_name":"web","file_path":"main.go"}`)
	if r.Text != "1: package main\n2: \n3: func main() {}" {
		t.Fatalf("numbered: %q", r.Text)
	}
	// a long file is paged, and the next page reaches its end
	r, _ = s.Eval(`GetSourceCode {"app_name":"web","file_path":"h/handlers.go"}`)
	if !strings.Contains(r.Text, `continue with "start_line":`) || strings.Contains(r.Text, "truncated") {
		t.Fatalf("page 1: want a paging note and no generic cut: %q", r.Text[len(r.Text)-200:])
	}
	if len([]rune(r.Text)) > MaxText {
		t.Fatalf("page longer than the cap: %d", len([]rune(r.Text)))
	}
	found := false
	for start, i := 1, 0; i < 20; i++ {
		r, _ = s.Eval(fmt.Sprintf(`GetSourceCode {"app_name":"web","file_path":"h/handlers.go","start_line":%d}`, start))
		if strings.Contains(r.Text, "401: func Checkout()") {
			found = true
			break
		}
		var next int
		if _, err := fmt.Sscanf(r.Text[strings.LastIndex(r.Text, `"start_line":`):], `"start_line":%d`, &next); err != nil || next <= start {
			t.Fatalf("no progress from %d: %q", start, r.Text)
		}
		start = next
	}
	if !found {
		t.Fatal("paging never reached the last line")
	}
	r, _ = s.Eval(`GetSourceCode {"app_name":"web","file_path":"main.go","start_line":99}`)
	if !strings.Contains(r.Text, "past the end") {
		t.Fatalf("start_line past end: %q", r.Text)
	}
	// grep on one file sees the whole file (no paging), with line numbers
	r, _ = s.Eval(`GetSourceCode {"app_name":"web","file_path":"h/handlers.go"} | grep for\s*\{`)
	if r.Value == nil || *r.Value != 1 || !strings.HasPrefix(r.Text, "401: ") {
		t.Fatalf("grep one file: %+v", r)
	}
	// the whole service at once: only listed files, "<path>:<line>: <text>"
	r, _ = s.Eval(`GetSourceCode {"app_name":"web"} | grep (?i)package|for\s*\{`)
	if r.Value == nil || *r.Value != 3 || !strings.Contains(r.Text, "h/handlers.go:401: func Checkout()") || !strings.Contains(r.Text, "main.go:1: package main") {
		t.Fatalf("service search: %+v", r)
	}
	if strings.Contains(r.Text, "unlisted") {
		t.Fatal("service search read a file that is not listed")
	}
	// the help's own search patterns compile and stay under the grep length limit
	for _, l := range strings.Split(codePathHelp, "\n") {
		if i := strings.Index(l, "(?i)"); i >= 0 {
			pat := l[i:]
			if _, err := s.Eval(`GetSourceCode {"app_name":"web"} | grep ` + pat); err != nil {
				t.Errorf("help pattern %q: %v", pat, err)
			}
		}
	}
	// nothing outside code/<app>/ and never the answer file
	for _, e := range []string{`GetSourceCode {"app_name":"web","file_path":"../../metadata.json"}`, `GetSourceCode {"app_name":".."}`,
		`GetSourceCode {"app_name":"web/../.."}`, `GetSourceCode {"app_name":"nope"}`} {
		r, err := s.Eval(e)
		if err == nil && strings.Contains(r.Text, "SECRET-ANSWER") {
			t.Fatalf("%s leaked the answer", e)
		}
	}
	if _, err := s.Eval(`GetSourceCode {"file_path":"main.go"}`); err == nil {
		t.Fatal("app_name is required")
	}
}
