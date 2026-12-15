package server

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/pipeline"
)

var pipelineBase = "sources: {prometheus: {type: prometheus, url: 'http://x'}}\nrules: [" + absRules + "]\n" +
	"kube_state: {kubeconfig: /k}\nworkload_spec: true\nvocab: v0.2\npeer_diff: {enabled: true}\ndifferential: {enabled: true}\ndep_localization: {}\n"

var absRules, _ = filepath.Abs("../../rules")

// pipeline.diagnose: an unknown, unconfigured or repeated stage, or an empty list, is a configuration error; a valid
// order reaches the engine; no pipeline section leaves the engine on today's order.
func TestPipelineConfig(t *testing.T) {
	for body, want := range map[string]string{
		"pipeline: {diagnose: [rules, diff-trees]}\n":       "unknown stage",
		"pipeline: {diagnose: [rules, model]}\n":            "not configured",
		"pipeline: {diagnose: [rules, peer_diff, rules]}\n": "twice",
		"pipeline: {diagnose: []}\n":                        "at least one",
	} {
		if _, err := loadYAML(t, pipelineBase+body); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", body, err, want)
		}
	}
	c, err := loadYAML(t, pipelineBase+"pipeline: {diagnose: [differential, peer_diff, dep_localization, rules]}\n")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := ruleEngine(c, Sources{})
	if err != nil || !reflect.DeepEqual(eng.Pipeline, []string{"differential", "peer_diff", "dep_localization", "rules"}) {
		t.Fatalf("%v %v", eng.Pipeline, err)
	}
	c, err = loadYAML(t, pipelineBase)
	if err != nil {
		t.Fatal(err)
	}
	if eng, err = ruleEngine(c, Sources{}); err != nil || eng.Pipeline != nil ||
		!reflect.DeepEqual(pipeline.Names(eng.Stages), []string{"differential", "peer_diff", "dep_localization"}) {
		t.Fatalf("default: %v %v %v", eng.Pipeline, pipeline.Names(eng.Stages), err)
	}
}

// pipeline.arbitration: first / conservative (with or without an order); another value, or arbitrate_model without
// conservative, is a configuration error; the setting reaches the engine; none = the zero options (first).
func TestPipelineArbitrationConfig(t *testing.T) {
	for body, want := range map[string]string{
		"pipeline: {arbitration: majority}\n":                     "want first or conservative",
		"pipeline: {arbitrate_model: true}\n":                     "only with arbitration: conservative",
		"pipeline: {arbitration: first, arbitrate_model: true}\n": "only with arbitration: conservative",
		"pipeline: {}\n": "at least one",
	} {
		if _, err := loadYAML(t, pipelineBase+body); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", body, err, want)
		}
	}
	for body, want := range map[string]pipeline.Options{
		"":                                 {},
		"pipeline: {arbitration: first}\n": {Mode: pipeline.First},
		"pipeline: {arbitration: conservative, arbitrate_model: true}\n":               {Mode: pipeline.Conservative, ArbitrateModel: true},
		"pipeline: {arbitration: conservative, diagnose: [rules, dep_localization]}\n": {Mode: pipeline.Conservative},
	} {
		c, err := loadYAML(t, pipelineBase+body)
		if err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		eng, err := ruleEngine(c, Sources{})
		if err != nil || eng.Arbitration.Mode != want.Mode || eng.Arbitration.ArbitrateModel != want.ArbitrateModel || eng.Arbitration.Status != nil {
			t.Errorf("%q: %+v %v, want %+v", body, eng.Arbitration, err, want)
		}
	}
}
