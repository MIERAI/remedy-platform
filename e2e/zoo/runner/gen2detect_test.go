package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/server"
)

// stray_cluster, upstream_facts, resync_cause: only when named (on keeps its four parts), each sets only its key, and
// the platform loads the result.
func TestGen2KnobsDetectParts(t *testing.T) {
	dir := t.TempDir()
	cfg := zooTemplate(t, dir)
	load := func(v string) (*server.Config, string) {
		t.Helper()
		got, err := gen2FixesOn(cfg, env(map[string]string{"ZOO_GEN2_FIXES": v}))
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
		return c, got
	}
	_, on := load("on")
	for _, k := range []string{"stray_cluster", "upstream_facts", "resync_cause"} {
		if strings.Contains(on, k) {
			t.Errorf("on turned on %s", k)
		}
	}
	for _, part := range []string{"stray_cluster", "upstream_facts", "resync_cause"} {
		c, got := load(part)
		x := c.Fixes20261214
		if x == nil || x.StrayCluster != (part == "stray_cluster") || x.UpstreamFacts != (part == "upstream_facts") || x.ResyncCause != (part == "resync_cause") {
			t.Errorf("%s: %+v", part, x)
		}
		if c.FixesOf() != (axisrules.Fixes{}) || len(c.RecentChange.BaselineMarkers) != 0 {
			t.Errorf("%s turned on more: %+v %+v", part, c.FixesOf(), c.RecentChange)
		}
		if !strings.Contains(got, "fixes_2026_12_14: {"+part+": true}") {
			t.Errorf("%s: %s", part, got[len(cfg)-10:])
		}
	}
	c, _ := load(strings.Join(gen2FixParts, ","))
	if x := c.Fixes20261214; !x.Origin || !x.StrayCluster || !x.UpstreamFacts || !x.ResyncCause || len(c.RecentChange.BaselineMarkers) != 1 {
		t.Errorf("all: %+v", x)
	}
}

// container_scope: only when named; sets only its key, which decide reads (axisrules.Fixes.ContainerScope).
func TestGen2KnobsContainerScope(t *testing.T) {
	dir := t.TempDir()
	cfg := zooTemplate(t, dir)
	on, err := gen2FixesOn(cfg, env(map[string]string{"ZOO_GEN2_FIXES": "on"}))
	if err != nil || strings.Contains(on, "container_scope") {
		t.Fatalf("on: %v %v", err, strings.Contains(on, "container_scope"))
	}
	got, err := gen2FixesOn(cfg, env(map[string]string{"ZOO_GEN2_FIXES": "container_scope"}))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "remedy.yaml")
	if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := server.LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.FixesOf() != (axisrules.Fixes{ContainerScope: true}) || !strings.Contains(got, "fixes_2026_12_14: {container_scope: true}") {
		t.Errorf("%+v %s", c.FixesOf(), got[len(cfg)-10:])
	}
}
