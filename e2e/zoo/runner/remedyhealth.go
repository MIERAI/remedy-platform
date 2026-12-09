package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// Remedy not running (incident 2026-12-09): a stale config made `remedy once` refuse to start, every pass of a
// scenario exited at once ("once: exit status 1" in the log), and the scenario still ran its whole detection window
// (10–40 minutes) and was scored "undetected" / "no alert", once even counted valid. A scenario in which the platform
// under test never ran measures nothing: the loop stops it early and marks it invalid, like an unclean baseline.
const (
	remedyDownFails = 3               // failed passes in a row
	remedyDownGrace = 2 * time.Minute // from the first pass, without a single successful one
)

// remedyPass: one `remedy once` of the scenario loop. Err is empty when the pass ran (a report came back, errors
// inside it included: remedy ran and said what went wrong), else the failure in one line.
type remedyPass struct {
	At  time.Time // when the pass started
	Err string
}

// remedyDown decides from the passes so far (oldest first) whether remedy is not running in this scenario: the
// invalid reason, or "" while it still counts. It fires on maxFails failed passes in a row (also after a successful
// one: remedy stopped running mid-scenario), or when the passes since the first one, grace or longer ago, are all
// failures (slow failing passes never reach maxFails in time). A pass still running is not in the list, so a pass
// that hangs is judged when it returns (once has its own timeout).
func remedyDown(passes []remedyPass, now time.Time, maxFails int, grace time.Duration) string {
	if len(passes) == 0 {
		return ""
	}
	ok, run, first := false, 0, ""
	for _, p := range passes {
		if p.Err == "" {
			ok, run, first = true, 0, ""
			continue
		}
		if run == 0 {
			first = p.Err
		}
		run++
	}
	switch {
	case run == 0:
		return ""
	case run >= maxFails:
		return "remedy not running: " + oneLine(first, 200)
	case !ok && now.Sub(passes[0].At) >= grace:
		return fmt.Sprintf("remedy not running: no successful pass in %s: %s", grace, oneLine(first, 200))
	}
	return ""
}

// oneLine: s trimmed to its first non-empty line, at most n bytes.
func oneLine(s string, n int) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			s = l
			break
		}
	}
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

// lastLine: the last non-empty line written to the log at path from byte off on (what a failed pass printed:
// `remedy: <error>` is its last stderr line), "" when nothing was.
func lastLine(path string, off int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return ""
	}
	b, _ := io.ReadAll(io.LimitReader(f, 1<<20))
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// logSize: the current size of the log at path, 0 when it does not exist yet.
func logSize(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.Size()
	}
	return 0
}
