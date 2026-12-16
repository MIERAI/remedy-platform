package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/server"
)

// zooTemplate: the zoo's own remedy.yaml with its placeholders filled as the runner fills them.
func zooTemplate(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "remedy.zoo.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.NewReplacer("@W@", dir, "@REPO@", dir, "@STATE@", filepath.Join(dir, "state"), "@PROM@", "9090", "@NS@", "storefront-a",
		"@MODEL@", "m", "@ADAPTER@", "ollama-model.py", "@LANG@", "zh").Replace(string(b))
}

// all three switches of gen1knobs.go, as renderConfig applies them
func applyGen1(s string, getenv func(string) string, read func(string) ([]byte, error)) (string, error) {
	var err error
	if s, err = vocabOn(s, getenv); err != nil {
		return "", err
	}
	if s, err = gen1FixesOn(s, getenv); err != nil {
		return "", err
	}
	return actionAllowOn(s, getenv, read)
}

func noFile(string) ([]byte, error) { return nil, errors.New("no file") }

// Unset or off: the rendered config byte for byte.
func TestGen1KnobsOffChangesNothing(t *testing.T) {
	cfg := zooTemplate(t, t.TempDir())
	for _, m := range []map[string]string{nil, {"ZOO_VOCAB": "off", "ZOO_GEN1_FIXES": "off", "ZOO_ACTION_ALLOW": "off"}, {"ZOO_VOCAB": " ", "ZOO_GEN1_FIXES": ""}} {
		got, err := applyGen1(cfg, env(m), noFile)
		if err != nil || got != cfg {
			t.Fatalf("%v: the config must be as rendered (err %v)", m, err)
		}
	}
	if gen1EnvSummary(env(nil)) != "" {
		t.Error("summary of nothing")
	}
}

const allowFile = `# example: only the revert of the commit and the single-object resync
min_confidence: 0.5
rules:
  - {where: credentials, actions: []}
  - {where: network, actions: []}
  - {where: admission, actions: []}
default: [revert, gitops/resync]
mitigations: []
`

// On: the zoo template with every switch loads as the platform loads it, with each value set.
func TestGen1KnobsOnLoad(t *testing.T) {
	dir := t.TempDir()
	cfg := zooTemplate(t, dir)
	read := func(p string) ([]byte, error) {
		if p != "/ops/allow.yaml" {
			return nil, os.ErrNotExist
		}
		return []byte(allowFile), nil
	}
	got, err := applyGen1(cfg, env(map[string]string{"ZOO_VOCAB": "v0.2", "ZOO_GEN1_FIXES": "on", "ZOO_ACTION_ALLOW": "/ops/allow.yaml"}), read)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "remedy.yaml")
	if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := server.LoadConfig(p)
	if err != nil {
		t.Fatalf("%v\n%s", err, got)
	}
	if c.VocabOf() != decide.VocabV02 {
		t.Errorf("vocab %q", c.Vocab)
	}
	if !c.WorkloadSpec || c.RecentChange == nil || c.RecentChange.Lookback == 0 {
		t.Errorf("recent_change %+v workload_spec %v", c.RecentChange, c.WorkloadSpec)
	}
	if !c.Verify.Discriminating || !c.Verify.Cure || c.Verify.Hold == 0 {
		t.Errorf("verify %+v", c.Verify)
	}
	if !c.Gate.ExcludeRolloutCures || !c.Gate.LabBypass {
		t.Errorf("gate %+v", c.Gate)
	}
	a := c.AllowPolicy()
	if a == nil || a.MinConfidence != 0.5 || len(a.Rules) != 3 || a.Rules[2].Where != "admission" || len(a.Rules[0].Actions) != 0 {
		t.Fatalf("allow %+v", a)
	}
	if len(a.Default) != 2 || a.Default[1] != "gitops/resync" || a.Mitigations == nil || len(a.Mitigations) != 0 {
		t.Errorf("allow default %v mitigations %#v (an empty list is none, not omitted)", a.Default, a.Mitigations)
	}
	// one at a time: only that section changes
	only, err := applyGen1(cfg, env(map[string]string{"ZOO_VOCAB": "v0.2"}), noFile)
	if err != nil || only != cfg+"vocab: v0.2\n" {
		t.Errorf("vocab alone: %v\n%s", err, only[len(cfg)-20:])
	}
	only3, err := applyGen1(cfg, env(map[string]string{"ZOO_VOCAB": "v0.3"}), noFile)
	if err != nil || only3 != cfg+"vocab: v0.3\n" {
		t.Errorf("vocab v0.3 alone: %v\n%s", err, only3[len(cfg)-20:])
	}
	p3 := filepath.Join(dir, "remedy-v03.yaml")
	if err := os.WriteFile(p3, []byte(only3), 0o644); err != nil {
		t.Fatal(err)
	}
	if c3, err := server.LoadConfig(p3); err != nil || c3.VocabOf() != decide.VocabV03 {
		t.Errorf("v0.3 load: %v", err)
	}
	only4, err := applyGen1(cfg, env(map[string]string{"ZOO_VOCAB": "v0.4"}), noFile)
	if err != nil || only4 != cfg+"vocab: v0.4\n" {
		t.Errorf("vocab v0.4 alone: %v\n%s", err, only4[len(cfg)-20:])
	}
	p4 := filepath.Join(dir, "remedy-v04.yaml")
	if err := os.WriteFile(p4, []byte(only4), 0o644); err != nil {
		t.Fatal(err)
	}
	if c4, err := server.LoadConfig(p4); err != nil || c4.VocabOf() != decide.VocabV04 {
		t.Errorf("v0.4 load: %v", err)
	}
	if s := gen1EnvSummary(env(map[string]string{"ZOO_GEN1_FIXES": "on"})); s != "ZOO_GEN1_FIXES=on" {
		t.Errorf("summary %q", s)
	}
}

func TestGen1KnobsRefuse(t *testing.T) {
	cfg := zooTemplate(t, t.TempDir())
	bad := func(s string) func(string) ([]byte, error) {
		return func(string) ([]byte, error) { return []byte(s), nil }
	}
	for name, c := range map[string]struct {
		cfg  string
		m    map[string]string
		read func(string) ([]byte, error)
	}{
		"unknown vocab":           {cfg, map[string]string{"ZOO_VOCAB": "v3"}, noFile},
		"vocab twice":             {cfg + "vocab: v0.2\n", map[string]string{"ZOO_VOCAB": "v0.2"}, noFile},
		"vocab v0.3 twice":        {cfg + "vocab: v0.3\n", map[string]string{"ZOO_VOCAB": "v0.3"}, noFile},
		"unknown vocab v0.5":      {cfg, map[string]string{"ZOO_VOCAB": "v0.5"}, noFile},
		"unknown fixes value":     {cfg, map[string]string{"ZOO_GEN1_FIXES": "yes"}, noFile},
		"removed config_refs":     {cfg, map[string]string{"ZOO_GEN1_FIXES": "config_refs"}, noFile},
		"removed facts_only":      {cfg, map[string]string{"ZOO_GEN1_FIXES": "resolved,facts_only"}, noFile},
		"verify one-line":         {"recent_change: {source: p}\nverify: {hold: 2m}\n", map[string]string{"ZOO_GEN1_FIXES": "on"}, noFile},
		"cure already set":        {"recent_change: {source: p}\nverify:\n  cure: false\n", map[string]string{"ZOO_GEN1_FIXES": "on"}, noFile},
		"allow file missing":      {cfg, map[string]string{"ZOO_ACTION_ALLOW": "/nope"}, noFile},
		"allow unknown key":       {cfg, map[string]string{"ZOO_ACTION_ALLOW": "/f"}, bad("rulez: []\n")},
		"allow unknown action":    {cfg, map[string]string{"ZOO_ACTION_ALLOW": "/f"}, bad("default: [merge]\n")},
		"allow unknown op":        {cfg, map[string]string{"ZOO_ACTION_ALLOW": "/f"}, bad("default: [gitops/delete-everything]\n")},
		"allow empty file":        {cfg, map[string]string{"ZOO_ACTION_ALLOW": "/f"}, bad("")},
		"action_policy already":   {cfg + "action_policy: {tier: default}\n", map[string]string{"ZOO_ACTION_ALLOW": "/f"}, bad(allowFile)},
		"allow unknown where":     {cfg, map[string]string{"ZOO_ACTION_ALLOW": "/f"}, bad("rules: [{where: cluster, actions: []}]\n")},
		"allow mitigation not op": {cfg, map[string]string{"ZOO_ACTION_ALLOW": "/f"}, bad("mitigations: [rollback]\n")},
	} {
		if _, err := applyGen1(c.cfg, env(c.m), c.read); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
	// resolved alone does not add workload_spec
	if got, err := gen1FixesOn("recent_change: {source: p}\n", env(map[string]string{"ZOO_GEN1_FIXES": "resolved"})); err != nil || strings.Contains(got, "workload_spec") {
		t.Errorf("resolved: %v\n%s", err, got)
	}
	// a config without the sections gets them as one-line sections
	got, err := gen1FixesOn("recent_change: {source: p}\n", env(map[string]string{"ZOO_GEN1_FIXES": "on"}))
	if err != nil || got != "recent_change: {source: p}\nworkload_spec: true\nverify: {discriminating: true, cure: true}\ngate: {exclude_rollout_cures: true}\n" {
		t.Errorf("%v\n%s", err, got)
	}
}

// ZOO_GEN1_FIXES=<part>: resolved is the one part left (on also adds workload_spec); the removed parts are refused.
func TestGen1FixesParts(t *testing.T) {
	dir := t.TempDir()
	cfg := zooTemplate(t, dir)
	load := func(v string) *server.Config {
		t.Helper()
		got, err := gen1FixesOn(cfg, env(map[string]string{"ZOO_GEN1_FIXES": v}))
		if err != nil {
			t.Fatalf("%s: %v", v, err)
		}
		p := filepath.Join(dir, "remedy.yaml")
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		c, err := server.LoadConfig(p)
		if err != nil {
			t.Fatalf("%s: %v\n%s", v, err, got)
		}
		return c
	}
	for _, v := range []string{"resolved", "on"} {
		c := load(v)
		if !c.Verify.Discriminating || !c.Verify.Cure || !c.Gate.ExcludeRolloutCures || (v == "on" && !c.WorkloadSpec) {
			t.Errorf("%s: verify %+v gate %+v workload_spec %v", v, c.Verify, c.Gate, c.WorkloadSpec)
		}
	}
	if _, err := gen1FixesOn(cfg, env(map[string]string{"ZOO_GEN1_FIXES": "resolved,nope"})); err == nil {
		t.Error("an unknown part must be refused")
	}
	for _, v := range []string{"config_refs", "facts_only", "config_refs,resolved"} {
		if _, err := gen1FixesOn(cfg, env(map[string]string{"ZOO_GEN1_FIXES": v})); err == nil || !strings.Contains(err.Error(), "removed") {
			t.Errorf("%s must be refused as removed: %v", v, err)
		}
	}
}
