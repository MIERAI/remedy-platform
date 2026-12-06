package logpat

import (
	"regexp"
	"testing"
)

func TestUnquote(t *testing.T) {
	cases := []struct{ in, want string }{
		{`"idle-in-transaction timeout"`, `idle-in-transaction timeout`},
		{`'orders_id_seq'`, `orders_id_seq`},
		{`  "(?i)nextval.*orders_id_seq"  `, `(?i)nextval.*orders_id_seq`},
		{`"reached maximum value of sequence "orders_id_seq""`, `reached maximum value of sequence "orders_id_seq"`},
		{`"reached maximum value of sequence \"orders_id_seq\""`, `reached maximum value of sequence \"orders_id_seq\"`},
		{`"level":"error"`, `level":"error`},
		{`(?i)error`, `(?i)error`}, // not quoted
		{`"error`, `"error`},       // unbalanced
		{`"error'`, `"error'`},     // mismatched
		{`x"y"`, `x"y"`},           // quotes not around the whole regex
		{`""`, `""`},               // nothing inside
		{`" "`, `" "`},             // blank inside
		{`"foo\"`, `"foo\"`},       // inner part is no regex (trailing backslash)
		{`"(unclosed"`, `"(unclosed"`},
	}
	for _, c := range cases {
		if got := Unquote(c.in); got != c.want {
			t.Errorf("Unquote(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// The unquoted pattern matches every line the quoted one matched, and finds the plain log line.
func TestUnquoteWidens(t *testing.T) {
	lines := []string{
		`ERROR: terminating connection due to idle-in-transaction timeout`,
		`msg="idle-in-transaction timeout"`,
		`ERROR: nextval: reached maximum value of sequence "orders_id_seq" (2147483647)`,
		`{"level":"error","msg":"boom"}`,
	}
	for _, c := range []struct {
		pat   string
		plain int // index of a line the quoted pattern misses and the unquoted one must find, -1 = none
	}{
		{`"idle-in-transaction timeout"`, 0},
		{`'idle-in-transaction timeout'`, 0},
		{`"reached maximum value of sequence "orders_id_seq""`, 2},
		{`"reached maximum value of sequence \"orders_id_seq\""`, 2},
		{`"level":"error"`, -1},
		{`"a"|"b"`, -1},
	} {
		q, u := regexp.MustCompile(c.pat), regexp.MustCompile(Unquote(c.pat))
		for _, l := range lines {
			if q.MatchString(l) && !u.MatchString(l) {
				t.Errorf("%q matched %q but %q does not", c.pat, l, Unquote(c.pat))
			}
		}
		if c.plain >= 0 && (q.MatchString(lines[c.plain]) || !u.MatchString(lines[c.plain])) {
			t.Errorf("%q: want quoted miss / unquoted hit on %q", c.pat, lines[c.plain])
		}
	}
}
