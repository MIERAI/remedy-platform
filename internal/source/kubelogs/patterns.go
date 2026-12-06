package kubelogs

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Pattern limits: the digest is a few short lines, whatever the logs hold.
const (
	MaxPatterns = 5
	MinRepeats  = 2   // an error seen once is in the raw lines already
	PatternLen  = 160 // characters of the example line
)

var (
	tsPrefixRe = regexp.MustCompile(`^\s*\[?\d{4}[-/]\d{2}[-/]\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?\]?\s*`)
	uuidRe     = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	hexRe      = regexp.MustCompile(`(?i)\b(?:0x)?[0-9a-f]{8,}\b`)
	numRe      = regexp.MustCompile(`\d+`)
	spaceRe    = regexp.MustCompile(`\s+`)
)

// Pattern: one repeated error line shape.
type Pattern struct {
	Count   int
	Example string // the latest line of this shape (already redacted by Redact), cut to PatternLen
}

// normalize: the line with what changes between occurrences masked (leading timestamp, UUIDs, long hex ids, numbers),
// so "order 17 failed after 5012 ms" and "order 18 failed after 4987 ms" count as one pattern.
func normalize(l string) string {
	l = tsPrefixRe.ReplaceAllString(l, "")
	l = uuidRe.ReplaceAllString(l, "<id>")
	l = hexRe.ReplaceAllString(l, "<id>")
	l = numRe.ReplaceAllString(l, "N")
	return spaceRe.ReplaceAllString(strings.TrimSpace(l), " ")
}

// ErrorPatterns: the error-like lines (ErrorPattern) of all containers grouped by shape, repeated ones only, most
// frequent first (ties: the shape seen first), at most MaxPatterns. The lines are the redacted ones from the reader.
func ErrorPatterns(cs []Container) []Pattern {
	type agg struct {
		Pattern
		order int
	}
	by := map[string]*agg{}
	n := 0
	for _, c := range cs {
		for _, l := range c.Lines {
			if !ErrorPattern.MatchString(l) {
				continue
			}
			k := normalize(l)
			a := by[k]
			if a == nil {
				a = &agg{order: n}
				by[k] = a
				n++
			}
			a.Count++
			a.Example = l
		}
	}
	var out []*agg
	for _, a := range by {
		if a.Count >= MinRepeats {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].order < out[j].order
	})
	if len(out) > MaxPatterns {
		out = out[:MaxPatterns]
	}
	ps := make([]Pattern, len(out))
	for i, a := range out {
		ex := tsPrefixRe.ReplaceAllString(a.Example, "")
		if r := []rune(strings.TrimSpace(ex)); len(r) > PatternLen {
			ex = string(r[:PatternLen]) + "…"
		} else {
			ex = string(r)
		}
		ps[i] = Pattern{Count: a.Count, Example: ex}
	}
	return ps
}

// patternText: the digest section of the logs document ("" when no error shape repeats).
func patternText(cs []Container) string {
	ps := ErrorPatterns(cs)
	if len(ps) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Repeated error lines in the lines below (same line with numbers / ids masked; count, latest example; most frequent first):\n")
	for _, p := range ps {
		fmt.Fprintf(&b, "  ×%d  %s\n", p.Count, p.Example)
	}
	return b.String()
}
