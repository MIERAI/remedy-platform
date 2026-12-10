package fixer

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// A successful plugin's stderr lines reach the log, bounded in count and length.
func TestForwardLog(t *testing.T) {
	var buf bytes.Buffer
	c := &Client{Log: slog.New(slog.NewTextHandler(&buf, nil))}
	c.forwardLog("gitops", "apply", "first line\n\n  second line  \n")
	out := buf.String()
	if !strings.Contains(out, `line="first line"`) || !strings.Contains(out, `line="second line"`) || strings.Count(out, "plugin log") != 2 {
		t.Fatalf("log:\n%s", out)
	}
	buf.Reset()
	c.forwardLog("gitops", "apply", strings.Repeat("x\n", maxLogLines+5)+strings.Repeat("y", maxLogLine+10))
	out = buf.String()
	if strings.Count(out, `line=x`) != maxLogLines || !strings.Contains(out, "truncated") {
		t.Fatalf("not bounded:\n%s", out)
	}
	buf.Reset()
	c.forwardLog("gitops", "apply", "")
	if buf.Len() != 0 {
		t.Fatalf("empty stderr logged: %s", buf.String())
	}
}
