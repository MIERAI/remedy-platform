package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/context/workloadspec"
	"github.com/MIERAI/remedy-platform/internal/server"
)

// Unset or off: the rendered config byte for byte, and no baseline commit.
func TestGen2KnobsOffChangesNothing(t *testing.T) {
	cfg := zooTemplate(t, t.TempDir())
	for _, m := range []map[string]string{nil, {"ZOO_GEN2_FIXES": "off"}, {"ZOO_GEN2_FIXES": " "}} {
		got, err := gen2FixesOn(cfg, env(m))
		if err != nil || got != cfg {
			t.Fatalf("%v: the config must be as rendered (err %v)", m, err)
		}
		if gen2BaselineOn(env(m)) {
			t.Fatalf("%v: baseline commit on", m)
		}
	}
	if _, err := gen2FixesOn(cfg, env(map[string]string{"ZOO_GEN2_FIXES": "origin,nope"})); err == nil {
		t.Fatal("unknown part accepted")
	}
}

// on: the platform loads the config with every switch and the marker; one part at a time sets only that part.
func TestGen2KnobsOn(t *testing.T) {
	dir := t.TempDir()
	cfg := zooTemplate(t, dir)
	load := func(v string) *server.Config {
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
		return c
	}
	c := load("on")
	if c.FixesOf() != (axisrules.Fixes{Origin: true, StrayOverDrift: true, DriftMemory: true}) {
		t.Errorf("fixes %+v", c.FixesOf())
	}
	if c.RecentChange == nil || len(c.RecentChange.BaselineMarkers) != 1 || c.RecentChange.BaselineMarkers[0] != gen2BaselineMarker || !c.WorkloadSpec {
		t.Errorf("recent_change %+v", c.RecentChange)
	}
	if !gen2BaselineOn(env(map[string]string{"ZOO_GEN2_FIXES": "on"})) {
		t.Error("baseline commit off")
	}
	c = load("drift_memory")
	if c.FixesOf() != (axisrules.Fixes{DriftMemory: true}) || len(c.RecentChange.BaselineMarkers) != 0 {
		t.Errorf("one part: %+v %+v", c.FixesOf(), c.RecentChange)
	}
	c = load("baseline")
	if c.FixesOf().Any() || len(c.RecentChange.BaselineMarkers) != 1 {
		t.Errorf("baseline only: %+v %+v", c.FixesOf(), c.RecentChange)
	}
}

// The runner's baseline commit is what the platform finds as the lane's baseline, and only for that lane.
func TestBaselineMessageFound(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"commit", "-q", "--allow-empty", "-m", baselineMessage("zoo", "storefront-a")}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-C", dir}, args...)...)
		d := at.Format(time.RFC3339)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_AUTHOR_DATE="+d, "GIT_COMMITTER_DATE="+d)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	m := []string{gen2BaselineMarker}
	if got, ok := workloadspec.BaselineAt(context.Background(), dir, "storefront-a", m, at.Add(time.Minute)); !ok || !got.Equal(at) {
		t.Fatalf("own lane: %v %v", got, ok)
	}
	if _, ok := workloadspec.BaselineAt(context.Background(), dir, "storefront-ab", m, at.Add(time.Minute)); ok {
		t.Fatal("another lane found the baseline")
	}
	if !strings.Contains(gen1EnvSummary(env(map[string]string{"ZOO_GEN2_FIXES": "on"})), "ZOO_GEN2_FIXES=on") {
		t.Error("summary")
	}
}
