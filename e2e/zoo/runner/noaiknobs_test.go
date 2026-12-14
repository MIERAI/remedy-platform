package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/server"
)

// ZOO_NOAI_FIXES: unset / off = byte for byte; deploc adds its block and the platform loads it, with and without the ai
// section (the queue's no-model config is the zoo config without ai:); unknown parts and configs the block cannot go
// into are errors.
func TestNoAIKnobs(t *testing.T) {
	dir := t.TempDir()
	cfg := zooTemplate(t, dir)
	for _, v := range []string{"", "off", " off "} {
		got, err := noaiFixesOn(cfg, env(map[string]string{"ZOO_NOAI_FIXES": v}))
		if err != nil || got != cfg {
			t.Fatalf("%q: changed (%v)", v, err)
		}
	}
	noModel := regexp.MustCompile(`(?ms)^ai:\n(?:[ \t#].*?\n|\n)*`).ReplaceAllString(cfg, "")
	if strings.Contains(noModel, "\nai:") {
		t.Fatal("no-model config still has ai:")
	}
	for _, base := range []string{cfg, noModel} {
		for _, v := range []string{"deploc", "on", " deploc "} {
			got, err := noaiFixesOn(base, env(map[string]string{"ZOO_NOAI_FIXES": v}))
			if err != nil {
				t.Fatal(err)
			}
			if got != base+"dep_localization: {source: prometheus}\n" {
				t.Fatalf("%q: %s", v, got[len(base)-50:])
			}
			p := filepath.Join(dir, "remedy.yaml")
			if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
			c, err := server.LoadConfig(p)
			if err != nil {
				t.Fatalf("%v", err)
			}
			if c.DepLocalization == nil || c.DepLocalization.Source != "prometheus" {
				t.Fatalf("block %+v", c.DepLocalization)
			}
		}
	}
	for v, want := range map[string]string{
		"nope":    "want on, off or a comma list of diffdx, peerdiff, deploc",
		"deploc,": "want on, off",
	} {
		if _, err := noaiFixesOn(cfg, env(map[string]string{"ZOO_NOAI_FIXES": v})); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", v, err)
		}
	}
	if _, err := noaiFixesOn(cfg+"dep_localization: {}\n", env(map[string]string{"ZOO_NOAI_FIXES": "deploc"})); err == nil {
		t.Error("a second block")
	}
	noKS := regexp.MustCompile(`(?m)^kube_state:.*\n`).ReplaceAllString(cfg, "")
	if _, err := noaiFixesOn(noKS, env(map[string]string{"ZOO_NOAI_FIXES": "deploc"})); err == nil || !strings.Contains(err.Error(), "needs kube_state") {
		t.Errorf("without kube_state: %v", err)
	}
}

// peerdiff: only by name (on keeps meaning deploc only), its block loads, and with deploc the blocks follow the
// stages' order (peerdiff before deploc).
func TestNoAIKnobsPeerDiff(t *testing.T) {
	dir := t.TempDir()
	cfg := zooTemplate(t, dir)
	got, err := noaiFixesOn(cfg, env(map[string]string{"ZOO_NOAI_FIXES": "peerdiff"}))
	if err != nil || got != cfg+"peer_diff: {enabled: true}\n" {
		t.Fatalf("%v\n%s", err, got)
	}
	p := filepath.Join(dir, "remedy.yaml")
	if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := server.LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.PeerDiff == nil || !c.PeerDiff.Enabled || c.DepLocalization != nil {
		t.Fatalf("%+v %+v", c.PeerDiff, c.DepLocalization)
	}
	both, err := noaiFixesOn(cfg, env(map[string]string{"ZOO_NOAI_FIXES": "deploc,peerdiff"}))
	if err != nil || both != cfg+"peer_diff: {enabled: true}\ndep_localization: {source: prometheus}\n" {
		t.Fatalf("%v\n%s", err, both)
	}
	if _, err := noaiFixesOn(got, env(map[string]string{"ZOO_NOAI_FIXES": "peerdiff"})); err == nil {
		t.Error("a second peer_diff block")
	}
	noKS := regexp.MustCompile(`(?m)^kube_state:.*\n`).ReplaceAllString(cfg, "")
	if _, err := noaiFixesOn(noKS, env(map[string]string{"ZOO_NOAI_FIXES": "peerdiff"})); err == nil {
		t.Error("accepted without kube_state")
	}
}
