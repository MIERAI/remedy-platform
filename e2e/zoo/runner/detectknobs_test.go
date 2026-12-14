package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/server"
)

func TestDetectFixesOffChangesNothing(t *testing.T) {
	cfg := zooTemplate(t, t.TempDir())
	for _, m := range []map[string]string{nil, {"ZOO_DETECT_FIXES": "off"}, {"ZOO_DETECT_FIXES": " "}} {
		if got, err := detectFixesOn(cfg, env(m)); err != nil || got != cfg {
			t.Fatalf("%v: the config must be as rendered (err %v)", m, err)
		}
	}
}

// On: the zoo template loads as the platform loads it, with each switch set; with ZOO_GEN1_FIXES too.
func TestDetectFixesOnLoad(t *testing.T) {
	dir := t.TempDir()
	cfg := zooTemplate(t, dir)
	load := func(s string) *server.Config {
		t.Helper()
		p := filepath.Join(dir, "remedy.yaml")
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		c, err := server.LoadConfig(p)
		if err != nil {
			t.Fatalf("%v\n%s", err, s)
		}
		return c
	}
	for _, gen1 := range []string{"", "on"} {
		s, err := applyGen1(cfg, env(map[string]string{"ZOO_GEN1_FIXES": gen1}), noFile)
		if err != nil {
			t.Fatal(err)
		}
		got, err := detectFixesOn(s, env(map[string]string{"ZOO_DETECT_FIXES": "on"}))
		if err != nil {
			t.Fatal(err)
		}
		c := load(got)
		if c.KubeState == nil || !c.KubeState.ClusterWide || len(c.KubeState.Appliers) != 1 {
			t.Errorf("kube_state %+v", c.KubeState)
		}
		if c.RecentChange == nil || !c.RecentChange.Upstream || c.RecentChange.Lookback == 0 || c.RecentChange.ConfigRefs != (gen1 == "on") {
			t.Errorf("recent_change %+v", c.RecentChange)
		}
		if !c.Verify.ResyncCause || c.Verify.Hold == 0 || c.Verify.Cure != (gen1 == "on") {
			t.Errorf("verify %+v", c.Verify)
		}
	}
	// one at a time: only that key
	for part, want := range map[string]func(*server.Config) bool{
		"cluster_wide": func(c *server.Config) bool {
			return c.KubeState.ClusterWide && !c.RecentChange.Upstream && !c.Verify.ResyncCause
		},
		"upstream": func(c *server.Config) bool {
			return !c.KubeState.ClusterWide && c.RecentChange.Upstream && !c.Verify.ResyncCause
		},
		"resync_cause": func(c *server.Config) bool {
			return !c.KubeState.ClusterWide && !c.RecentChange.Upstream && c.Verify.ResyncCause
		},
	} {
		got, err := detectFixesOn(cfg, env(map[string]string{"ZOO_DETECT_FIXES": part}))
		if err != nil {
			t.Fatal(err)
		}
		if !want(load(got)) {
			t.Errorf("%s alone", part)
		}
		if n := len(strings.Split(got, "\n")) - len(strings.Split(cfg, "\n")); n > 1 {
			t.Errorf("%s: %d lines added", part, n)
		}
	}
}

func TestDetectFixesRefuse(t *testing.T) {
	cfg := zooTemplate(t, t.TempDir())
	for name, c := range map[string]struct {
		cfg string
		v   string
	}{
		"unknown part":       {cfg, "cluster"},
		"no kube_state line": {"recent_change: {source: p}\n", "cluster_wide"},
		"cluster_wide twice": {strings.Replace(cfg, "appliers:", "cluster_wide: false, appliers:", 1), "cluster_wide"},
		"no recent_change":   {"kube_state: {kubeconfig: k}\n", "upstream"},
		"resync without ks":  {"workload_spec: true\nverify:\n  hold: 2m\n", "resync_cause"},
		"verify one-line":    {"workload_spec: true\nkube_state: {kubeconfig: k}\nverify: {hold: 2m}\n", "resync_cause"},
		"resync already set": {"workload_spec: true\nkube_state: {kubeconfig: k}\nverify:\n  resync_cause: false\n", "resync_cause"},
	} {
		if _, err := detectFixesOn(c.cfg, env(map[string]string{"ZOO_DETECT_FIXES": c.v})); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
}
