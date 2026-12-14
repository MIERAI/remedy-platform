package diffdx

import (
	"regexp"
	"strconv"
	"strings"
)

// Generic kubectl text helpers (tables, describe events) and the one error-text signal the trees read. Kept inside the
// package so it stands alone.

// Row: one row of a kubectl table, by column header.
type Row map[string]string

// Table parses a kubectl table: the first line is the header; columns are split at the header's column starts.
// Lines before a NAME header (messages such as "No resources found") give no rows.
func Table(text string) []Row {
	lines := nonEmpty(text)
	if len(lines) < 2 || !strings.HasPrefix(strings.TrimSpace(lines[0]), "NAME") {
		return nil
	}
	head := lines[0]
	var starts []int
	var names []string
	for i := 0; i < len(head); {
		for i < len(head) && head[i] == ' ' {
			i++
		}
		if i >= len(head) {
			break
		}
		j := i
		for j < len(head) && !(head[j] == ' ' && (j+1 >= len(head) || head[j+1] == ' ')) {
			j++
		}
		starts = append(starts, i)
		names = append(names, strings.TrimSpace(head[i:j]))
		i = j
	}
	var rows []Row
	for _, l := range lines[1:] {
		r := Row{}
		for c := range starts {
			a, b := starts[c], len(l)
			if c+1 < len(starts) {
				b = starts[c+1]
			}
			if a >= len(l) {
				break
			}
			r[names[c]] = strings.TrimSpace(l[a:min(b, len(l))])
		}
		if r["NAME"] != "" {
			rows = append(rows, r)
		}
	}
	return rows
}

func nonEmpty(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, strings.TrimRight(l, " "))
		}
	}
	return out
}

// Ratio reads "a/b" (READY columns); ok=false when it is not one.
func Ratio(s string) (a, b int, ok bool) {
	x, y, found := strings.Cut(strings.TrimSpace(s), "/")
	if !found {
		return 0, 0, false
	}
	var e1, e2 error
	a, e1 = strconv.Atoi(x)
	b, e2 = strconv.Atoi(y)
	return a, b, e1 == nil && e2 == nil
}

// Restarts reads the RESTARTS column ("2 (28s ago)" → 2).
func Restarts(s string) int {
	f := strings.Fields(s)
	if len(f) == 0 {
		return 0
	}
	n, _ := strconv.Atoi(f[0])
	return n
}

// PodUnhealthy: a pod row that is not running and ready, or has restarted.
func PodUnhealthy(r Row) bool {
	st := r["STATUS"]
	if st != "Running" && st != "Completed" && st != "Succeeded" {
		return true
	}
	if a, b, ok := Ratio(r["READY"]); ok && a < b {
		return true
	}
	return Restarts(r["RESTARTS"]) > 0
}

// DescribedEvent: one event line of describe output.
type DescribedEvent struct{ Type, Reason, Message string }

var eventLine = regexp.MustCompile(`^\s*(Normal|Warning)\s+(\S+)\s+(.*?)\s{2,}(\S.*?)\s{2,}(.*)$`)

// DescribeEvents: the events of a describe output (the "Events:" section).
func DescribeEvents(describe string) []DescribedEvent {
	i := strings.Index(describe, "\nEvents:")
	if i < 0 {
		return nil
	}
	var out []DescribedEvent
	for _, l := range strings.Split(describe[i+1:], "\n")[1:] {
		if m := eventLine.FindStringSubmatch(l); m != nil {
			out = append(out, DescribedEvent{Type: m[1], Reason: m[2], Message: strings.TrimSpace(m[5])})
		}
	}
	return out
}

// SigConnErrors: the signal of an error text that is a connection failure (Facts.Signals).
const SigConnErrors = "connection_errors"

var (
	reDBLock   = regexp.MustCompile(`(?i)lock wait|deadlock|could not obtain lock|lock timeout|canceling statement due to lock|blocked by (pid|session|process)`)
	reDBErrors = regexp.MustCompile(`(?i)too many (clients|connections)|remaining connection slots|sqlstate|database (is )?(unavailable|locked)|connection pool (exhausted|timeout)`)
	reConn     = regexp.MustCompile(`(?i)connection refused|connection reset|no such host|i/o timeout|deadline exceeded|name resolution|dial tcp|upstream connect error|code = Unavailable|no route to host|network is unreachable|broken pipe|EOF`)
)

// ConnError: an error text (an error log line, an alert's error) that reports a connection failure: connection
// refused / reset / timeout / name resolution, and not a database lock or database error first.
func ConnError(text string) bool {
	return !reDBLock.MatchString(text) && !reDBErrors.MatchString(text) && reConn.MatchString(text)
}
