package ai

// Extra conclusion fields (Diagnoser.ExtraFields / ExtraReminder; off by default): an external answer format — a
// public benchmark's, say — asked for as extra keys of the conclusion object and recorded verbatim in Run.Extra. A
// record only: nothing the platform decides reads them (the look-alike gate reads them as answer fields, like
// category and where), and they are not re-checked (the claims are).

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// ExtraField: one extra key of the conclusion object (Diagnoser.ExtraFields).
type ExtraField struct {
	Name string `json:"name"` // JSON key
	Desc string `json:"desc"` // what to put there, shown to the model
}

// extraPrompt: the prompt section of the extra fields ("" when there are none: the prompt is then as before).
func extraPrompt(fs []ExtraField) string {
	if len(fs) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\nEXTRA CONCLUSION FIELDS — also put these keys into the \"conclusion\" object (strings). They restate your\n" +
		"conclusion in another format; they must agree with your accepted hypothesis and its claims:\n")
	for _, f := range fs {
		fmt.Fprintf(&sb, "  %q: %s\n", f.Name, strings.TrimSpace(f.Desc))
	}
	return sb.String()
}

// extraValues: the extra fields of the conclusion object in a raw reply (missing keys are left out).
func extraValues(text string, fs []ExtraField) map[string]string {
	i := strings.Index(text, "{")
	if len(fs) == 0 || i < 0 {
		return nil
	}
	var top map[string]json.RawMessage
	if json.NewDecoder(strings.NewReader(text[i:])).Decode(&top) != nil {
		return nil
	}
	var conc map[string]json.RawMessage
	_ = json.Unmarshal(top["conclusion"], &conc)
	out := map[string]string{}
	for _, f := range fs {
		raw, ok := conc[f.Name]
		if !ok {
			raw, ok = top[f.Name] // models often put them next to "conclusion" instead of inside it
		}
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) != nil {
			s = string(raw)
		}
		out[f.Name] = truncate(s, 300)
	}
	return out
}

// recordExtra: a conclude reply's extra fields into Run.Extra (a revision that leaves a key out keeps the earlier
// value) and, with the fields on, the reply itself into Run.ExtraReply.
func (st *runState) recordExtra(text string) {
	if len(st.d.ExtraFields) == 0 {
		return
	}
	st.run.ExtraReply = text
	for k, v := range extraValues(text, st.d.ExtraFields) {
		if st.run.Extra == nil {
			st.run.Extra = map[string]string{}
		}
		st.run.Extra[k] = v
	}
}

// missingExtra: the extra fields with no (or an empty) value, in declaration order.
func missingExtra(fs []ExtraField, got map[string]string) []ExtraField {
	var out []ExtraField
	for _, f := range fs {
		if strings.TrimSpace(got[f.Name]) == "" {
			out = append(out, f)
		}
	}
	return out
}

// ExtraTurnPrompt: the one turn after an accepted conclusion that left extra fields out.
func ExtraTurnPrompt(turn int, reply string, missing []ExtraField) string {
	names := make([]string, len(missing))
	example := make([]string, len(missing))
	for i, f := range missing {
		names[i] = fmt.Sprintf("%q", f.Name)
		example[i] = names[i] + `:"..."`
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n[turn %d] you concluded and the platform ACCEPTED the conclusion:\n%s\n", turn, truncate(reply, 6000))
	fmt.Fprintf(&b, "\n## Now\nThe conclusion is missing required field(s): %s (see EXTRA CONCLUSION FIELDS in your instructions for "+
		"what each must hold). Fill them in so they restate the accepted conclusion; use only the evidence above (no queries, "+
		"do not change the conclusion). Reply with ONE JSON object holding just these keys: {%s}.\n",
		strings.Join(names, ", "), strings.Join(example, ","))
	return b.String()
}

// extraTurn: asks once for the extra fields an accepted conclusion left out and records the ones the reply fills
// (keys inside a "conclusion" object or at the top level). Fields already set are never overwritten. A failed
// call or an unparsable reply leaves Run.Extra as it was.
func (st *runState) extraTurn(ctx context.Context, reply string, missing []ExtraField) {
	text, err := st.complete(ctx, st.renderLog()+ExtraTurnPrompt(st.run.Turns, reply, missing))
	st.run.ExtraTurns++
	if err != nil {
		st.run.Transcript = append(st.run.Transcript, Turn{Feedback: []string{"extra-fields turn failed: " + truncate(err.Error(), 300)}})
		return
	}
	st.run.ExtraFillReply = text
	st.run.Transcript = append(st.run.Transcript, Turn{Reply: truncate(text, 2000), Feedback: []string{"extra-fields turn"}})
	vals := extraValues(text, missing)
	if len(vals) == 0 {
		if i := strings.Index(text, "{"); i >= 0 {
			if fixed, ok := closeJSON(text[i:]); ok {
				if vals = extraValues(fixed, missing); len(vals) > 0 {
					st.run.ExtraRepaired = true
				}
			}
		}
	}
	for k, v := range vals {
		if strings.TrimSpace(v) == "" {
			continue
		}
		if st.run.Extra == nil {
			st.run.Extra = map[string]string{}
		}
		st.run.Extra[k] = v
		st.run.ExtraFilled = append(st.run.ExtraFilled, k)
	}
	sort.Strings(st.run.ExtraFilled)
}

// closeJSON: s (starting at its first '{') with the closers it lacks at the end appended: a closing quote when it
// ends inside a string, then the missing '}' / ']' in order. Nothing else is changed. ok = false when nothing is
// missing (the first value is complete), when a bracket does not match, or when s ends right after an escape
// backslash. Whether the result parses is the caller's check.
func closeJSON(s string) (string, bool) {
	var stack []byte
	inStr, esc := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			stack = append(stack, '}')
		case '[':
			stack = append(stack, ']')
		case '}', ']':
			if len(stack) == 0 || stack[len(stack)-1] != c {
				return "", false
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return "", false // the first value is complete
			}
		}
	}
	if len(stack) == 0 || esc {
		return "", false
	}
	var b strings.Builder
	b.WriteString(s)
	if inStr {
		b.WriteByte('"')
	}
	for i := len(stack) - 1; i >= 0; i-- {
		b.WriteByte(stack[i])
	}
	return b.String(), true
}
