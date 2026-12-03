package obsgap

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Matcher: one label matcher of a selector.
type Matcher struct {
	Name  string
	Op    string // = != =~ !~
	Value string
}

// Selector: metric{matchers} — the series an SLI (and its absent() alert) is about.
type Selector struct {
	Metric   string
	Matchers []Matcher
}

// String renders the selector as PromQL (matchers in their original order).
func (s Selector) String() string {
	var parts []string
	for _, m := range s.Matchers {
		parts = append(parts, m.Name+m.Op+strconv.Quote(m.Value))
	}
	return s.Metric + "{" + strings.Join(parts, ",") + "}"
}

// Eq: the value of an equality matcher on name ("" , false when there is none).
func (s Selector) Eq(name string) (string, bool) {
	for _, m := range s.Matchers {
		if m.Name == name && m.Op == "=" {
			return m.Value, true
		}
	}
	return "", false
}

// Without: the selector minus every matcher on name.
func (s Selector) Without(name string) Selector {
	out := Selector{Metric: s.Metric}
	for _, m := range s.Matchers {
		if m.Name != name {
			out.Matchers = append(out.Matchers, m)
		}
	}
	return out
}

// Only: the selector with just the matchers on the given names (others dropped).
func (s Selector) Only(names ...string) Selector {
	keep := map[string]bool{}
	for _, n := range names {
		keep[n] = true
	}
	out := Selector{Metric: s.Metric}
	for _, m := range s.Matchers {
		if keep[m.Name] {
			out.Matchers = append(out.Matchers, m)
		}
	}
	return out
}

// EqNames: the label names with an equality matcher, sorted.
func (s Selector) EqNames() []string {
	var out []string
	for _, m := range s.Matchers {
		if m.Op == "=" {
			out = append(out, m.Name)
		}
	}
	sort.Strings(out)
	return out
}

// ParseSelector parses `metric{a="b", c=~"d"}` (the metric name may be omitted when __name__ is
// matched; the braces may be omitted when there are no matchers). Only what SLI selectors use.
func ParseSelector(s string) (Selector, error) {
	s = strings.TrimSpace(s)
	var out Selector
	i := strings.IndexByte(s, '{')
	if i < 0 {
		if !isMetricName(s) {
			return out, fmt.Errorf("obsgap: not a selector: %q", s)
		}
		out.Metric = s
		return out, nil
	}
	out.Metric = strings.TrimSpace(s[:i])
	if out.Metric != "" && !isMetricName(out.Metric) {
		return out, fmt.Errorf("obsgap: bad metric name %q", out.Metric)
	}
	if !strings.HasSuffix(s, "}") {
		return out, fmt.Errorf("obsgap: unterminated selector %q", s)
	}
	ms, err := ParseMatchers(s[i+1 : len(s)-1])
	if err != nil {
		return out, err
	}
	for _, m := range ms {
		if m.Name == "__name__" && m.Op == "=" {
			out.Metric = m.Value
			continue
		}
		out.Matchers = append(out.Matchers, m)
	}
	if out.Metric == "" {
		return out, fmt.Errorf("obsgap: selector without a metric name: %q", s)
	}
	return out, nil
}

// ParseMatchers parses a comma-separated matcher list (`a="b", c!~"d"`), as written in an SLO's
// `matchers` (slo-platform app.yaml).
func ParseMatchers(s string) ([]Matcher, error) {
	var out []Matcher
	rest := strings.TrimSpace(s)
	for rest != "" {
		j := 0
		for j < len(rest) && (isNameChar(rest[j]) || (j > 0 && rest[j] >= '0' && rest[j] <= '9')) {
			j++
		}
		name := rest[:j]
		if name == "" {
			return nil, fmt.Errorf("obsgap: bad matcher list %q", s)
		}
		rest = strings.TrimLeft(rest[j:], " ")
		var op string
		for _, o := range []string{"=~", "!~", "!=", "="} {
			if strings.HasPrefix(rest, o) {
				op = o
				break
			}
		}
		if op == "" {
			return nil, fmt.Errorf("obsgap: matcher %s without an operator in %q", name, s)
		}
		rest = strings.TrimLeft(rest[len(op):], " ")
		if rest == "" || (rest[0] != '"' && rest[0] != '\'') {
			return nil, fmt.Errorf("obsgap: matcher %s: value must be quoted in %q", name, s)
		}
		q := rest[0]
		k := 1
		for k < len(rest) && rest[k] != q {
			if rest[k] == '\\' {
				k++
			}
			k++
		}
		if k >= len(rest) {
			return nil, fmt.Errorf("obsgap: unterminated value in %q", s)
		}
		raw := rest[:k+1]
		if q == '\'' {
			raw = `"` + strings.ReplaceAll(raw[1:len(raw)-1], `"`, `\"`) + `"`
		}
		v, err := strconv.Unquote(raw)
		if err != nil {
			return nil, fmt.Errorf("obsgap: value %s in %q: %w", raw, s, err)
		}
		out = append(out, Matcher{Name: name, Op: op, Value: v})
		rest = strings.TrimLeft(rest[k+1:], " ")
		if strings.HasPrefix(rest, ",") {
			rest = strings.TrimLeft(rest[1:], " ")
		} else if rest != "" {
			return nil, fmt.Errorf("obsgap: expected , in %q", s)
		}
	}
	return out, nil
}

// ParseAbsent finds the selector inside an absent(...) alert expression (Pyrra's SLOMetricAbsent is
// `absent(metric{...}) == 1`).
func ParseAbsent(expr string) (Selector, error) {
	i := strings.Index(expr, "absent(")
	if i < 0 {
		return Selector{}, fmt.Errorf("obsgap: no absent() in %q", expr)
	}
	rest := expr[i+len("absent("):]
	depth, inq := 0, byte(0)
	for k := 0; k < len(rest); k++ {
		c := rest[k]
		switch {
		case inq != 0:
			switch c {
			case '\\':
				k++
			case inq:
				inq = 0
			}
		case c == '"' || c == '\'':
			inq = c
		case c == '{' || c == '(':
			depth++
		case c == '}':
			depth--
		case c == ')':
			if depth == 0 {
				return ParseSelector(rest[:k])
			}
			depth--
		}
	}
	return Selector{}, fmt.Errorf("obsgap: unterminated absent() in %q", expr)
}

func isNameChar(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isMetricName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isNameChar(c) && c != ':' && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}
