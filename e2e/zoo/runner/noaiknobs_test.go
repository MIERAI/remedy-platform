package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/server"
)

// ZOO_NOAI_FIXES: unset / off = the config byte for byte; peerdiff adds its section and the platform loads it; an
// unknown part is an error.
func TestNoAIFixes(t *testing.T) {
	dir := t.TempDir()
	cfg := zooTemplate(t, dir)
	for _, v := range []string{"", "off"} {
		got, err := noaiFixesOn(cfg, env(map[string]string{"ZOO_NOAI_FIXES": v}))
		if err != nil || got != cfg {
			t.Fatalf("%q changed the config: %v", v, err)
		}
	}
	got, err := noaiFixesOn(cfg, env(map[string]string{"ZOO_NOAI_FIXES": "peerdiff"}))
	if err != nil || !strings.HasSuffix(got, "peer_diff: {enabled: true}\n") {
		t.Fatalf("%v\n%s", err, got)
	}
	p := filepath.Join(dir, "remedy.yaml")
	if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := server.LoadConfig(p)
	if err != nil {
		t.Fatalf("%v\n%s", err, got)
	}
	if c.PeerDiff == nil || !c.PeerDiff.Enabled {
		t.Errorf("not on: %+v", c.PeerDiff)
	}
	if _, err := noaiFixesOn(cfg, env(map[string]string{"ZOO_NOAI_FIXES": "peerdiff,nope"})); err == nil {
		t.Error("unknown part accepted")
	}
	if _, err := noaiFixesOn(got, env(map[string]string{"ZOO_NOAI_FIXES": "peerdiff"})); err == nil {
		t.Error("second peer_diff section accepted")
	}
}
