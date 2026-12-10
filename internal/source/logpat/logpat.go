// Package logpat normalizes the regex of a log grep query (logs:…:grep:<regex>, events:grep:<regex>).
package logpat

import (
	"regexp"
	"strings"
)

// Unquote drops one pair of matching quotes ("…" or '…') wrapped around the whole regex, plus the
// surrounding blanks. A model often writes grep:"idle-in-transaction timeout" as it would on a shell;
// RE2 then reads the quotes as literal characters and nothing matches. A line that matches "X" contains
// a match of X, so the result only widens the match: a pattern that meant the quotes literally keeps
// every line it found. Quotes inside stay as they are (grep:"sequence "orders_id_seq"" becomes
// sequence "orders_id_seq"). When the inner part is blank or is not a valid regex (a trailing \"), the
// pattern is returned trimmed but otherwise unchanged.
func Unquote(pat string) string {
	p := strings.TrimSpace(pat)
	if len(p) < 3 {
		return p
	}
	q := p[0]
	if (q != '"' && q != '\'') || p[len(p)-1] != q {
		return p
	}
	inner := p[1 : len(p)-1]
	if strings.TrimSpace(inner) == "" {
		return p
	}
	if _, err := regexp.Compile(inner); err != nil {
		return p
	}
	return inner
}
