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

// ZOO_GEN2_FIXES is removed: any value is refused, pointing to the new knob.
func TestGen2FixesRemoved(t *testing.T) {
	if err := gen2FixesRemoved(env(nil)); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"on", "off", "revert_only_cause"} {
		if err := gen2FixesRemoved(env(map[string]string{"ZOO_GEN2_FIXES": v})); err == nil || !strings.Contains(err.Error(), "ZOO_REVERT_ONLY_CAUSE") {
			t.Errorf("%q: %v", v, err)
		}
	}
}

// The zoo configs carry the baseline marker the runner commits, and the platform loads them with every former
// fixes_2026_12_14 part on (the drift parts: kube_state and workload_spec are there).
func TestZooConfigBaselineAndParts(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "remedy.yaml")
	if err := os.WriteFile(p, []byte(zooTemplate(t, dir)), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := server.LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.RecentChange == nil || len(c.RecentChange.BaselineMarkers) != 1 || c.RecentChange.BaselineMarkers[0] != gen2BaselineMarker || !c.WorkloadSpec || c.KubeState == nil {
		t.Errorf("recent_change %+v", c.RecentChange)
	}
	// revert_only_cause is a platform default with workload_spec (2026-12-17), so the zoo baseline has it
	if c.FixesOf() != (axisrules.Fixes{Origin: true, StrayOverDrift: true, DriftMemory: true, RevertOnlyCause: true}) {
		t.Errorf("fixes %+v", c.FixesOf())
	}
	// so are revert_recent_commit (recent_change + workload_spec) and verify.revert_cause (kube_state + workload_spec)
	if !c.ActionPolicy.RevertRecentCommit || !c.Verify.RevertCause {
		t.Errorf("revert_recent_commit %v revert_cause %v, want both on", c.ActionPolicy.RevertRecentCommit, c.Verify.RevertCause)
	}
}

// ZOO_REVERT_ONLY_CAUSE=on: action_policy.revert_only_cause, alone or joined to the allow-list's section; unset / off
// = as rendered.
func TestRevertOnlyCauseKnob(t *testing.T) {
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
	for _, v := range []string{"", "off"} {
		if got, err := revertOnlyCauseOn(cfg, env(map[string]string{"ZOO_REVERT_ONLY_CAUSE": v})); err != nil || got != cfg {
			t.Fatalf("%q: as rendered (err %v)", v, err)
		}
	}
	on := env(map[string]string{"ZOO_REVERT_ONLY_CAUSE": "on"})
	got, err := revertOnlyCauseOn(cfg, on)
	if err != nil || got != cfg+"action_policy: {revert_only_cause: true}\n" || !load(got).FixesOf().RevertOnlyCause {
		t.Fatalf("alone: %v\n%s", err, got[len(cfg)-20:])
	}
	read := func(string) ([]byte, error) { return []byte(allowFile), nil }
	withAllow, err := actionAllowOn(cfg, env(map[string]string{"ZOO_ACTION_ALLOW": "/f"}), read)
	if err != nil {
		t.Fatal(err)
	}
	got, err = revertOnlyCauseOn(withAllow, on)
	if err != nil {
		t.Fatal(err)
	}
	if c := load(got); !c.FixesOf().RevertOnlyCause || c.AllowPolicy() == nil || c.AllowPolicy().MinConfidence != 0.5 {
		t.Errorf("with the allow-list: %+v\n%s", c.ActionPolicy, got[len(cfg):])
	}
	if c := load(must2(revertOnlyCauseOn(cfg+"action_policy: {tier: default}\n", on))); !c.FixesOf().RevertOnlyCause || c.ActionPolicy.Tier != "default" {
		t.Errorf("one-line: %+v", c.ActionPolicy)
	}
	for name, bad := range map[string]string{
		"twice":         cfg + "action_policy: {revert_only_cause: false}\n",
		"twice (block)": cfg + "action_policy:\n  revert_only_cause: false\n",
	} {
		if _, err := revertOnlyCauseOn(bad, on); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := revertOnlyCauseOn(cfg, env(map[string]string{"ZOO_REVERT_ONLY_CAUSE": "yes"})); err == nil {
		t.Error("unknown value accepted")
	}
}

func must2(s string, err error) string {
	if err != nil {
		panic(err)
	}
	return s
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
	if !strings.Contains(gen1EnvSummary(env(map[string]string{"ZOO_REVERT_ONLY_CAUSE": "on"})), "ZOO_REVERT_ONLY_CAUSE=on") {
		t.Error("summary")
	}
}

// TestUntilNextSecond: the baseline commit's wait ends in the next whole second, never in the same one.
func TestUntilNextSecond(t *testing.T) {
	for _, ms := range []int{0, 1, 500, 949, 950, 999} {
		now := time.Date(2026, 12, 18, 11, 15, 45, ms*int(time.Millisecond), time.UTC)
		end := now.Add(untilNextSecond(now))
		if end.Unix() != now.Unix()+1 || end.Sub(now) <= 0 || end.Sub(now) > 1100*time.Millisecond {
			t.Errorf("%d ms: wait %v ends at %v", ms, end.Sub(now), end)
		}
	}
}
