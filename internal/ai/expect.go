package ai

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/bundle"
)

// Expect grammar (claims and rule verification share it):
//
//	>= N | > N | <= N | < N | == N | != N   numeric comparison against Value (N may be a k8s
//	                                        quantity: 512Mi, 40m; or scientific: 4.5e8)
//	== text | != text                       exact text comparison against Text when the result
//	                                        has no Value or text is not numeric
//	contains text                           case-insensitive substring of Text
//	!contains text                          the negation
//	empty | present                         the query returned nothing (no series, no value, no text) / something
//	                                        (also accepted: absent, "(empty)", "== (empty)", exists, !empty)
//
// Anything else is an invalid expectation (and the claim does not hold).

// EvalExpect evaluates expect against a result. ok=false means the condition does not hold; err is
// set when the expectation itself is malformed or not applicable to the result.
func EvalExpect(expect string, r port.Result) (bool, error) {
	e := strings.TrimSpace(expect)
	if e == "" {
		return false, fmt.Errorf("empty expect")
	}
	// an assertion about presence: "the series is absent" is a fact a claim may rest on (a metric that stopped)
	switch strings.ToLower(strings.Trim(e, `"'`)) {
	case "empty", "absent", "(empty)", "== (empty)", "== empty", "no data":
		return isEmpty(r), nil
	case "present", "exists", "!empty", "!= (empty)", "!= empty", "not empty":
		return !isEmpty(r), nil
	}
	// Tolerated shapes: a bare value means equality ("137", "OOMKilled"); "contains text=X" means
	// "contains X" (models echo the result format "text=..."). The value is still checked against the
	// platform's own result, so this only fixes the notation.
	if !strings.ContainsAny(e[:1], "<>=!") && !strings.ContainsAny(e, " \t") {
		e = "== " + e
	}
	for _, p := range []string{"contains text=", "!contains text=", "not contains text="} {
		if strings.HasPrefix(strings.ToLower(e), p) {
			e = e[:len(p)-len("text=")] + e[len(p):]
		}
	}
	lower := strings.ToLower(e)
	for _, p := range []struct {
		prefix string
		neg    bool
	}{{"!contains ", true}, {"not contains ", true}, {"contains ", false}} {
		if strings.HasPrefix(lower, p.prefix) {
			needle := strings.ToLower(strings.Trim(strings.TrimSpace(e[len(p.prefix):]), `"'`))
			if needle == "" {
				return false, fmt.Errorf("contains: empty text")
			}
			has := strings.Contains(strings.ToLower(r.Text), needle)
			return has != p.neg, nil
		}
	}
	for _, op := range []string{">=", "<=", "==", "!=", ">", "<"} {
		if !strings.HasPrefix(e, op) {
			continue
		}
		arg := strings.Trim(strings.TrimSpace(e[len(op):]), `"'`)
		if want, ok := parseNum(arg); ok {
			if r.Value == nil {
				// "== 1" against a text result such as "1"
				if got, ok := parseNum(r.Text); ok {
					return cmp(op, got, want), nil
				}
				return false, fmt.Errorf("numeric expect %q but result has no value (text %q)", e, r.Text)
			}
			return cmp(op, *r.Value, want), nil
		}
		switch op {
		case "==":
			return strings.EqualFold(strings.TrimSpace(r.Text), arg), nil
		case "!=":
			return !strings.EqualFold(strings.TrimSpace(r.Text), arg), nil
		}
		return false, fmt.Errorf("expect %q: %s needs a number", e, op)
	}
	return false, fmt.Errorf("unsupported expect %q (use >=, >, <=, <, ==, !=, contains)", e)
}

func parseNum(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f, true
	}
	if f, ok := bundle.ParseQuantity(s); ok {
		return f, true
	}
	return 0, false
}

func cmp(op string, got, want float64) bool {
	const eps = 1e-9
	switch op {
	case ">=":
		return got >= want-eps*math.Max(1, math.Abs(want))
	case "<=":
		return got <= want+eps*math.Max(1, math.Abs(want))
	case ">":
		return got > want
	case "<":
		return got < want
	case "==":
		return math.Abs(got-want) <= eps*math.Max(1, math.Abs(want))
	case "!=":
		return math.Abs(got-want) > eps*math.Max(1, math.Abs(want))
	}
	return false
}

// isEmpty: the query returned nothing at all.
func isEmpty(r port.Result) bool {
	return r.Value == nil && r.Series == 0 && strings.TrimSpace(r.Text) == ""
}
