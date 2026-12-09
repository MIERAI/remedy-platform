package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRemedyDown(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	fail := "once: exit status 1: remedy: config: unknown field \"x\""
	ok := func(s int) remedyPass { return remedyPass{At: at(s)} }
	bad := func(s int) remedyPass { return remedyPass{At: at(s), Err: fail} }
	cases := []struct {
		name   string
		passes []remedyPass
		now    int
		want   string // substring of the reason; "" = still counts
	}{
		{"no pass yet", nil, 600, ""},
		{"all good", []remedyPass{ok(0), ok(20), ok(40)}, 60, ""},
		{"one failure", []remedyPass{bad(0)}, 20, ""},
		{"two failures in grace", []remedyPass{bad(0), bad(20)}, 40, ""},
		// the 2026-12-09 case: remedy exits at once on every pass
		{"three in a row", []remedyPass{bad(0), bad(20), bad(40)}, 60, "remedy not running: " + fail},
		{"stopped mid-scenario", []remedyPass{ok(0), ok(20), bad(40), bad(60), bad(80)}, 100, "remedy not running: "},
		{"recovered between failures", []remedyPass{bad(0), bad(20), ok(40), bad(60), bad(80)}, 100, ""},
		// slow failing passes: never three in a row in time, but no success since the first, 2 min ago
		{"no success in grace", []remedyPass{bad(0), bad(130)}, 200, "no successful pass in 2m0s"},
		{"success then slow failures", []remedyPass{ok(0), bad(130)}, 300, ""},
		{"last pass good", []remedyPass{bad(0), bad(20), ok(200)}, 220, ""},
	}
	for _, c := range cases {
		got := remedyDown(c.passes, at(c.now), remedyDownFails, remedyDownGrace)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestRemedyDownReasonOneLine(t *testing.T) {
	long := "once: exit status 1: " + strings.Repeat("x", 500) + "\nsecond line"
	p := []remedyPass{{Err: long}, {Err: long}, {Err: long}}
	got := remedyDown(p, time.Time{}, 3, time.Minute)
	if strings.Contains(got, "\n") || strings.Contains(got, "second") || len(got) > 260 {
		t.Errorf("reason not trimmed to one short line: %q", got)
	}
}

func TestLastLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "remedy.log")
	if got := lastLine(path, 0); got != "" {
		t.Errorf("missing log: %q", got)
	}
	if err := os.WriteFile(path, []byte("{\"msg\":\"earlier pass\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	off := logSize(path)
	if got := lastLine(path, off); got != "" {
		t.Errorf("nothing new: %q", got)
	}
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = f.WriteString("remedy: load config: stale\n\n")
	f.Close()
	if got := lastLine(path, off); got != "remedy: load config: stale" {
		t.Errorf("got %q", got)
	}
}
