package kubelogs

import (
	"fmt"
	"strings"
	"testing"
)

func lines(ss ...string) []string { return ss }

func TestErrorPatternsGroupMaskAndOrder(t *testing.T) {
	var ls []string
	for i := 0; i < 7; i++ {
		ls = append(ls, fmt.Sprintf("2026-12-07T06:0%d:11.123Z level=error msg=\"order %d: tx timeout after %dms\" trace=%08x%08x", i, 100+i, 50+i, i, 99))
	}
	for i := 0; i < 3; i++ {
		ls = append(ls, fmt.Sprintf("ERROR connect to 10.0.0.%d:5432 failed: connection refused", i))
	}
	ls = append(ls, "ERROR something that happened once", "GET /healthz 200")
	// a secret in an error line goes through the reader's redaction before it reaches here
	ls = append(ls, Redact([]byte("ERROR login failed password=hunter2\nERROR login failed password=other"))...)
	ps := ErrorPatterns([]Container{{Lines: ls}})
	if len(ps) != 3 {
		t.Fatalf("patterns %+v", ps)
	}
	if ps[0].Count != 7 || !strings.Contains(ps[0].Example, "order 106") || strings.HasPrefix(ps[0].Example, "2026") {
		t.Errorf("first %+v", ps[0])
	}
	if ps[1].Count != 3 || ps[2].Count != 2 {
		t.Errorf("order %+v", ps)
	}
	for _, p := range ps {
		if strings.Contains(p.Example, "hunter2") || strings.Contains(p.Example, "something that happened once") {
			t.Errorf("leak / single %+v", p)
		}
	}
}

func TestErrorPatternsBounds(t *testing.T) {
	var ls []string
	for k := 0; k < 12; k++ {
		for i := 0; i < 2+k; i++ {
			ls = append(ls, fmt.Sprintf("error kind%c happened "+strings.Repeat("x", 400), 'a'+k))
		}
	}
	ps := ErrorPatterns([]Container{{Lines: ls}})
	if len(ps) != MaxPatterns || ps[0].Count != 13 {
		t.Fatalf("%d patterns, first %d", len(ps), ps[0].Count)
	}
	for _, p := range ps {
		if len([]rune(p.Example)) > PatternLen+1 {
			t.Errorf("example %d runes", len([]rune(p.Example)))
		}
	}
	if got := patternText([]Container{{Lines: ls}}); len(got) > 1200 {
		t.Errorf("digest %d bytes", len(got))
	}
}

// Normal logs add nothing: no repeated error shape, no digest (so the document is byte-identical to before).
func TestNoRepeatsNoDigest(t *testing.T) {
	cs := []Container{{Pod: "p", Name: "c", Lines: lines("GET / 200", "error: once", "info ready", "error: different")}}
	if patternText(cs) != "" {
		t.Fatal("digest for no repeated error")
	}
	p := &Provider{}
	if strings.Contains(p.text("ns", "w", cs, 0), "Repeated error lines") {
		t.Fatal("digest in document")
	}
}
