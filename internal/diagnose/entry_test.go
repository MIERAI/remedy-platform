package diagnose

import (
	"context"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// Diagnose fills Diagnosis.Entry through Engine.Entry; without it the field stays empty.
func TestEngineEntry(t *testing.T) {
	set, err := rule.NewSet(nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{Rules: set}
	d, err := e.Diagnose(context.Background(), contract.Symptom{ID: "s"})
	if err != nil || d.Entry != "" {
		t.Fatalf("no resolver: %q %v", d.Entry, err)
	}
	var seen contract.Diagnosis
	e.Entry = func(d contract.Diagnosis) string { seen = d; return "x@1" }
	d2, err := e.Diagnose(context.Background(), contract.Symptom{ID: "s"})
	if err != nil || d2.Entry != "x@1" || seen.Reason != d.Reason || seen.By != d.By {
		t.Fatalf("resolver: %q %v %+v", d2.Entry, err, seen)
	}
}
