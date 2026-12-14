package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/server"
)

// diffdx: only by name (on keeps meaning deploc only), its block loads, and with the other parts the blocks follow the
// stages' order (diffdx, peerdiff, deploc).
func TestNoAIKnobsDiffdx(t *testing.T) {
	dir := t.TempDir()
	cfg := zooTemplate(t, dir)
	got, err := noaiFixesOn(cfg, env(map[string]string{"ZOO_NOAI_FIXES": "diffdx"}))
	if err != nil || got != cfg+"differential: {enabled: true}\n" {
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
	if c.Differential == nil || !c.Differential.Enabled || c.PeerDiff != nil || c.DepLocalization != nil {
		t.Fatalf("%+v %+v %+v", c.Differential, c.PeerDiff, c.DepLocalization)
	}
	on, err := noaiFixesOn(cfg, env(map[string]string{"ZOO_NOAI_FIXES": "on"}))
	if err != nil || on != cfg+"dep_localization: {source: prometheus}\n" {
		t.Fatalf("on changed: %v\n%s", err, on)
	}
	all, err := noaiFixesOn(cfg, env(map[string]string{"ZOO_NOAI_FIXES": "deploc,peerdiff,diffdx"}))
	if err != nil || all != cfg+"differential: {enabled: true}\npeer_diff: {enabled: true}\ndep_localization: {source: prometheus}\n" {
		t.Fatalf("%v\n%s", err, all)
	}
	if _, err := noaiFixesOn(got, env(map[string]string{"ZOO_NOAI_FIXES": "diffdx"})); err == nil {
		t.Error("a second differential block")
	}
}
