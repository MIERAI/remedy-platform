package ai

import "strings"

// QuoteLabelValues repairs a PromQL selector whose label values were written without quotes
// (up{job=api,ns=~web-.*} becomes up{job="api",ns=~"web-.*"}). Only text inside {...} outside string
// literals is touched, and only matchers whose value is a bare word; a value containing a quote, a brace or
// a backtick is left alone. ok=false when nothing changed.
func QuoteLabelValues(expr string) (string, bool) {
	var out strings.Builder
	changed := false
	for i := 0; i < len(expr); {
		c := expr[i]
		switch c {
		case '"', '\'', '`':
			j := i + 1
			for j < len(expr) && expr[j] != c {
				if c != '`' && expr[j] == '\\' {
					j++
				}
				j++
			}
			j = min(j+1, len(expr))
			out.WriteString(expr[i:j])
			i = j
		case '{':
			end, fixed, ch := quoteMatchers(expr[i+1:])
			out.WriteByte('{')
			out.WriteString(fixed)
			changed = changed || ch
			i += 1 + end
		default:
			out.WriteByte(c)
			i++
		}
	}
	return out.String(), changed
}

// quoteMatchers handles the text after '{' up to and including the closing '}' (or the end).
// It returns how many bytes it consumed.
func quoteMatchers(s string) (int, string, bool) {
	var out strings.Builder
	changed := false
	i := 0
	for i < len(s) {
		// label name
		j := i
		for j < len(s) && s[j] != '=' && s[j] != '!' && s[j] != ',' && s[j] != '}' {
			j++
		}
		if j >= len(s) || s[j] == ',' || s[j] == '}' {
			out.WriteString(s[i:j])
			if j < len(s) {
				out.WriteByte(s[j])
				if s[j] == '}' {
					return j + 1, out.String(), changed
				}
			}
			i = j + 1
			continue
		}
		k := j
		for k < len(s) && (s[k] == '=' || s[k] == '!' || s[k] == '~') {
			k++
		}
		out.WriteString(s[i:k])
		for k < len(s) && s[k] == ' ' {
			out.WriteByte(' ')
			k++
		}
		if k < len(s) && (s[k] == '"' || s[k] == '\'' || s[k] == '`') {
			q := s[k]
			e := k + 1
			for e < len(s) && s[e] != q {
				if q != '`' && s[e] == '\\' {
					e++
				}
				e++
			}
			e = min(e+1, len(s))
			out.WriteString(s[k:e])
			i = e
			continue
		}
		e := k
		for e < len(s) && s[e] != ',' && s[e] != '}' {
			e++
		}
		val := strings.TrimSpace(s[k:e])
		if val == "" || strings.ContainsAny(val, "\"'`{") {
			out.WriteString(s[k:e])
		} else {
			out.WriteString(`"` + strings.ReplaceAll(val, `\`, `\\`) + `"`)
			changed = true
		}
		i = e
	}
	return len(s), out.String(), changed
}
