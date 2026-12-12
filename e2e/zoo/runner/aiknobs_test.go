package main

import (
	"strings"
	"testing"
)

const aiCfg = `model: x
ai:
  model: "m"
  timeout: 15m
  samples: 1
  max_turns: 10   # a comment stays
  max_queries: 16
  sources: [prometheus]
other:
  samples: 7
  max_turns: 99
`

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestAIKnobsApplyOnlyInsideAI(t *testing.T) {
	got, err := aiKnobsApply(aiCfg, env(map[string]string{"ZOO_AI_SAMPLES": "3", "ZOO_AI_MAX_QUERIES": " 32 "}))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"  samples: 3\n", "  max_queries: 32\n", "  max_turns: 10   # a comment stays\n", "other:\n  samples: 7\n  max_turns: 99\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Count(got, "samples: 3") != 1 {
		t.Error("only the ai section may change")
	}
}

func TestAIKnobsUnsetChangesNothing(t *testing.T) {
	got, err := aiKnobsApply(aiCfg, env(nil))
	if err != nil || got != aiCfg {
		t.Fatalf("unset must return the config as it is: %v", err)
	}
}

func TestAIKnobsRefuseWhatCannotBeApplied(t *testing.T) {
	for name, m := range map[string]map[string]string{
		"not a number": {"ZOO_AI_SAMPLES": "three"}, "too many samples": {"ZOO_AI_SAMPLES": "10"}, "zero": {"ZOO_AI_MAX_TURNS": "0"},
		"too many queries": {"ZOO_AI_MAX_QUERIES": "101"}, "negative": {"ZOO_AI_SAMPLES": "-1"}} {
		if _, err := aiKnobsApply(aiCfg, env(m)); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
	// a key the config does not have: a comparison that ran with the default would compare nothing
	if _, err := aiKnobsApply("ai:\n  model: m\n", env(map[string]string{"ZOO_AI_SAMPLES": "3"})); err == nil {
		t.Error("a missing key must be an error")
	}
	// a key that exists only outside the ai section does not count
	if _, err := aiKnobsApply("ai:\n  model: m\nother:\n  samples: 1\n", env(map[string]string{"ZOO_AI_SAMPLES": "3"})); err == nil {
		t.Error("a key outside the ai section must not be used")
	}
}

func TestAIEnvSummary(t *testing.T) {
	if got := aiEnvSummary(env(map[string]string{"ZOO_AI_SAMPLES": "3", "ZOO_AI_MAX_TURNS": "12"})); got != "samples=3 max_turns=12" {
		t.Errorf("summary %q", got)
	}
}

func TestKubeObjectsOn(t *testing.T) {
	cfg := "ai: {samples: 1}\nlogs: {kubeconfig: \"/w/kubeconfig\"}\nother: 1\n"
	got, err := kubeObjectsOn(cfg, env(map[string]string{"ZOO_KUBE_OBJECTS": "on"}))
	if err != nil || !strings.Contains(got, "logs: {kubeconfig: \"/w/kubeconfig\"}\nkube_objects: {kubeconfig: \"/w/kubeconfig\"}\nother: 1") {
		t.Fatalf("%q %v", got, err)
	}
	if again, _ := kubeObjectsOn(got, env(map[string]string{"ZOO_KUBE_OBJECTS": "on"})); again != got {
		t.Error("twice must not add it twice")
	}
	for _, v := range []string{""} {
		if g, err := kubeObjectsOn(cfg, env(map[string]string{"ZOO_KUBE_OBJECTS": v})); err != nil || g != cfg {
			t.Errorf("%q must leave the config alone", v)
		}
	}
	if _, err := kubeObjectsOn(cfg, env(map[string]string{"ZOO_KUBE_OBJECTS": "yes"})); err == nil {
		t.Error("a bad value is an error")
	}
	if _, err := kubeObjectsOn("ai: {}\n", env(map[string]string{"ZOO_KUBE_OBJECTS": "on"})); err == nil {
		t.Error("no logs line is an error")
	}
}

func TestKubeObjectsExtraKinds(t *testing.T) {
	cfg := "logs: {kubeconfig: \"/w/k\"}\n"
	got, err := kubeObjectsOn(cfg, env(map[string]string{"ZOO_KUBE_OBJECTS": "on", "ZOO_KUBE_EXTRA_KINDS": "podchaos.chaos-mesh.org,networkchaos.chaos-mesh.org"}))
	if err != nil || !strings.Contains(got, `kube_objects: {kubeconfig: "/w/k", extra_kinds: [podchaos.chaos-mesh.org, networkchaos.chaos-mesh.org]}`) {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := kubeObjectsOn(cfg, env(map[string]string{"ZOO_KUBE_OBJECTS": "on", "ZOO_KUBE_EXTRA_KINDS": "secrets"})); err == nil {
		t.Error("secrets must be refused")
	}
}

func TestDbObserveOn(t *testing.T) {
	cfg := "logs: {kubeconfig: \"/w/k\"}\nother: 1\n"
	got, err := dbObserveOn(cfg, env(map[string]string{"ZOO_DB_OBSERVE": "on"}), "storefront-zoob")
	if err != nil || !strings.Contains(got, "db_observe: {command: [kubectl, --kubeconfig, \"/w/k\", -n, storefront-zoob, exec, deploy/postgres, --, psql, -U, app, -d, app]}\nother: 1") {
		t.Fatalf("%q %v", got, err)
	}
	if again, _ := dbObserveOn(got, env(map[string]string{"ZOO_DB_OBSERVE": "on"}), "x"); again != got {
		t.Error("twice must not add it twice")
	}
	for _, v := range []string{""} {
		if g, err := dbObserveOn(cfg, env(map[string]string{"ZOO_DB_OBSERVE": v}), "ns"); err != nil || g != cfg {
			t.Errorf("%q leaves the config alone", v)
		}
	}
	for name, c := range map[string]struct{ v, cfg, ns string }{"bad value": {"yes", cfg, "ns"}, "no logs line": {"on", "a: 1\n", "ns"}, "no namespace": {"on", cfg, ""}} {
		if _, err := dbObserveOn(c.cfg, env(map[string]string{"ZOO_DB_OBSERVE": c.v}), c.ns); err == nil {
			t.Errorf("%s must be an error", name)
		}
	}
}

func TestExternalActorsOn(t *testing.T) {
	cfg := "logs: {kubeconfig: \"/w/k\"}\nother: 1\n"
	got, err := externalActorsOn(cfg, env(map[string]string{"ZOO_EXTERNAL_ACTORS": "podchaos.chaos-mesh.org,networkchaos.chaos-mesh.org"}))
	if err != nil || !strings.Contains(got, "external_actors: {kubeconfig: \"/w/k\", kinds: [podchaos.chaos-mesh.org, networkchaos.chaos-mesh.org]}\nother: 1") {
		t.Fatalf("%q %v", got, err)
	}
	if again, _ := externalActorsOn(got, env(map[string]string{"ZOO_EXTERNAL_ACTORS": "a.b.c"})); again != got {
		t.Error("twice must not add it twice")
	}
	for _, v := range []string{""} {
		if g, err := externalActorsOn(cfg, env(map[string]string{"ZOO_EXTERNAL_ACTORS": v})); err != nil || g != cfg {
			t.Errorf("%q leaves the config alone", v)
		}
	}
	for name, c := range map[string]struct{ v, cfg string }{"secrets": {"secrets", cfg}, "no logs line": {"a.b.c", "x: 1\n"}} {
		if _, err := externalActorsOn(c.cfg, env(map[string]string{"ZOO_EXTERNAL_ACTORS": c.v})); err == nil {
			t.Errorf("%s must be an error", name)
		}
	}
}

func TestAIChallengeOn(t *testing.T) {
	cfg := "ai:\n  samples: 1\n  max_queries: 16\n  other: 2\n"
	got, err := aiChallengeOn(cfg, env(map[string]string{"ZOO_AI_CHALLENGE": "block"}))
	if err != nil || !strings.Contains(got, "  max_queries: 16\n  challenge: block\n  other: 2") {
		t.Fatalf("%q %v", got, err)
	}
	if again, _ := aiChallengeOn(got, env(map[string]string{"ZOO_AI_CHALLENGE": "revise"})); again != got {
		t.Error("twice must not add it twice")
	}
	for _, v := range []string{"", "off"} {
		if g, err := aiChallengeOn(cfg, env(map[string]string{"ZOO_AI_CHALLENGE": v})); err != nil || g != cfg {
			t.Errorf("%q leaves the config alone", v)
		}
	}
	if _, err := aiChallengeOn(cfg, env(map[string]string{"ZOO_AI_CHALLENGE": "maybe"})); err == nil {
		t.Error("a bad value is an error")
	}
	if _, err := aiChallengeOn("ai:\n  samples: 1\n", env(map[string]string{"ZOO_AI_CHALLENGE": "revise"})); err == nil {
		t.Error("no max_queries line is an error")
	}
}

func TestOffRemovesTheDefaultSections(t *testing.T) {
	cfg := "logs: {kubeconfig: \"/w/k\"}\nkube_objects: {kubeconfig: \"/w/k\"}\ndb_observe: {command: [kubectl]}\nexternal_actors: {kubeconfig: \"/w/k\", kinds: [a.b.c]}\nother: 1\n"
	got, err := kubeObjectsOn(cfg, env(map[string]string{"ZOO_KUBE_OBJECTS": "off"}))
	if err != nil || strings.Contains(got, "kube_objects") || !strings.Contains(got, "db_observe") || !strings.Contains(got, "other: 1") {
		t.Fatalf("%q %v", got, err)
	}
	got, _ = dbObserveOn(got, env(map[string]string{"ZOO_DB_OBSERVE": "off"}), "ns")
	got, _ = externalActorsOn(got, env(map[string]string{"ZOO_EXTERNAL_ACTORS": "off"}))
	if got != "logs: {kubeconfig: \"/w/k\"}\nother: 1\n" {
		t.Errorf("all three removed, the rest kept: %q", got)
	}
	if again, _ := kubeObjectsOn(got, env(map[string]string{"ZOO_KUBE_OBJECTS": "off"})); again != got {
		t.Error("off on a config without the section is a no-op")
	}
}

func TestObserveRestricted(t *testing.T) {
	cfg := "kube_objects: {kubeconfig: \"/w/k\", broad: true, raw: true}\ndb_observe: {command: [kubectl], free_sql: true, raw: true}\n"
	got, err := observeRestricted(cfg, env(map[string]string{"ZOO_OBSERVE_LEVEL": "restricted"}))
	if err != nil || got != "kube_objects: {kubeconfig: \"/w/k\"}\ndb_observe: {command: [kubectl]}\n" {
		t.Fatalf("%q %v", got, err)
	}
	for _, v := range []string{"", "parity"} {
		if g, _ := observeRestricted(cfg, env(map[string]string{"ZOO_OBSERVE_LEVEL": v})); g != cfg {
			t.Errorf("%q leaves the template alone", v)
		}
	}
	if _, err := observeRestricted(cfg, env(map[string]string{"ZOO_OBSERVE_LEVEL": "x"})); err == nil {
		t.Error("a bad value is an error")
	}
}
