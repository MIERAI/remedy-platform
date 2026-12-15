package server

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
)

// The conservative arbitration against the first conclusion over the replay corpus's inputs (every recorded case and
// the synthetic stage incidents, with every model-free stage configured): the diagnoses that differ, listed. Only the
// synthetic conflict differs: no recorded case has two stages concluding, and the rules' conclusions are final.
func TestArbitrationDifferencesOnCorpus(t *testing.T) {
	cases, err := diagnose.LoadCases("../../testdata/cases")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	type input struct {
		s    contract.Symptom
		srcs port.Sources
	}
	var in []input
	for _, cs := range cases {
		in = append(in, input{cs.Symptom, casesrc.NewSources(cs)})
	}
	for _, s := range corpusStageSymptoms(at, true) {
		if err := corpusStageContexts.Enrich(context.Background(), &s); err != nil {
			t.Fatal(err)
		}
		in = append(in, input{s, Sources{"prometheus": &promFake{values: map[string]*float64{}}}})
	}
	dir := t.TempDir()
	first := corpusConfig(t, filepath.Join(dir, "first"), corpusStagesYAML)
	cons := corpusConfig(t, filepath.Join(dir, "conservative"), corpusStagesYAML+"pipeline: {arbitration: conservative}\n")
	var diffs []string
	for _, x := range in {
		var ds [2]contract.Diagnosis
		for i, c := range []*Config{first, cons} {
			eng, err := ruleEngine(c, x.srcs)
			if err != nil {
				t.Fatal(err)
			}
			eng.Now = func() time.Time { return at }
			if ds[i], err = eng.Diagnose(context.Background(), x.s); err != nil {
				t.Fatalf("%s: %v", x.s.ID, err)
			}
		}
		if a, b := canon(t, ds[0]), canon(t, ds[1]); a != b {
			diffs = append(diffs, fmt.Sprintf("%s: %s → %s (%s)", x.s.ID, ds[0].ID, ds[1].ID, ds[1].Reason))
		}
	}
	sort.Strings(diffs)
	for _, d := range diffs {
		t.Log(d)
	}
	if len(diffs) != 1 || diffs[0][:len("stage-conflict: ")] != "stage-conflict: " {
		t.Fatalf("%d inputs, differences: %q", len(in), diffs)
	}
}

// canon: d as JSON without its times (the model-free stages stamp their evidence with the clock).
func canon(t *testing.T, d contract.Diagnosis) string {
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return regexp.MustCompile(`"at":"[^"]*"`).ReplaceAllString(string(b), `"at":""`)
}
