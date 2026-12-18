package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/server"
)

// ZOO_REVERT_UPSTREAM / ZOO_REVERT_NETWORK_FIELDS / ZOO_REGRESSION_LAG / ZOO_REVIVED_RS: unset / off = as rendered; on puts each key
// into its section (verify: the zoo config's block; action_policy: joined with the allow-list and revert_only_cause);
// a second setting or an unknown value is refused.
func TestRepairKnobs(t *testing.T) {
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
		e := env(map[string]string{"ZOO_REVERT_UPSTREAM": v, "ZOO_REVERT_NETWORK_FIELDS": v, "ZOO_REGRESSION_LAG": v, "ZOO_REVERT_RECENT_COMMIT": v, "ZOO_REVIVED_RS": v})
		if got, err := repairKnobsOn(cfg, e); err != nil || got != cfg {
			t.Fatalf("%q: as rendered (err %v)", v, err)
		}
	}
	one := func(k string) func(string) string { return env(map[string]string{k: "on"}) }
	if c := load(must2(repairKnobsOn(cfg, one("ZOO_REGRESSION_LAG")))); !c.Verify.RegressionLagAware || !c.Verify.Trigger || c.ActionPolicy.RevertUpstream {
		t.Errorf("lag: %+v", c.Verify)
	}
	if c := load(must2(repairKnobsOn(cfg, one("ZOO_REVERT_CAUSE")))); !c.Verify.RevertCause || c.Verify.RegressionLagAware || c.ActionPolicy.RevertUpstream {
		t.Errorf("revert cause: %+v", c.Verify)
	}
	if got, err := repairKnobsOn(cfg, env(map[string]string{"ZOO_REVERT_CAUSE": "off"})); err != nil || got != cfg {
		t.Errorf("revert cause off: as rendered (err %v)", err)
	}
	if c := load(must2(repairKnobsOn(cfg, one("ZOO_REVERT_UPSTREAM")))); !c.ActionPolicy.RevertUpstream || c.ActionPolicy.RevertNetworkFields || c.Verify.RegressionLagAware {
		t.Errorf("upstream: %+v", c.ActionPolicy)
	}
	if c := load(must2(repairKnobsOn(cfg, one("ZOO_REVERT_NETWORK_FIELDS")))); !c.ActionPolicy.RevertNetworkFields || c.ActionPolicy.RevertUpstream {
		t.Errorf("network: %+v", c.ActionPolicy)
	}
	if c := load(must2(repairKnobsOn(cfg, one("ZOO_REVERT_RECENT_COMMIT")))); !c.ActionPolicy.RevertRecentCommit || c.ActionPolicy.RevertUpstream {
		t.Errorf("recent commit: %+v", c.ActionPolicy)
	}
	if c := load(must2(repairKnobsOn(cfg, one("ZOO_REVIVED_RS")))); c.RecentChange == nil || !c.RecentChange.RevivedReplicaSets || c.RecentChange.Source == "" || c.ActionPolicy.RevertUpstream {
		t.Errorf("revived: %+v", c.RecentChange)
	}
	if _, err := repairKnobsOn(strings.Replace(cfg, "recent_change: {", "recent_change: {revived_replicasets: false, ", 1), one("ZOO_REVIVED_RS")); err == nil {
		t.Error("twice (recent_change) accepted")
	}
	all := env(map[string]string{"ZOO_REVERT_ONLY_CAUSE": "on", "ZOO_REVERT_UPSTREAM": "on", "ZOO_REVERT_NETWORK_FIELDS": "on", "ZOO_REGRESSION_LAG": "on", "ZOO_REVERT_RECENT_COMMIT": "on"})
	read := func(string) ([]byte, error) { return []byte(allowFile), nil }
	s, err := actionAllowOn(cfg, env(map[string]string{"ZOO_ACTION_ALLOW": "/f"}), read)
	if err != nil {
		t.Fatal(err)
	}
	s = must2(repairKnobsOn(must2(revertOnlyCauseOn(s, all)), all))
	if c := load(s); !c.ActionPolicy.RevertUpstream || !c.ActionPolicy.RevertNetworkFields || !c.FixesOf().RevertOnlyCause ||
		c.AllowPolicy() == nil || !c.Verify.RegressionLagAware || !c.ActionPolicy.RevertRecentCommit {
		t.Errorf("all: %+v\n%s", c.ActionPolicy, s[len(cfg):])
	}
	if _, err := repairKnobsOn(cfg+"action_policy:\n  revert_upstream: false\n", one("ZOO_REVERT_UPSTREAM")); err == nil {
		t.Error("twice accepted")
	}
	if _, err := repairKnobsOn(strings.Replace(cfg, "verify:\n", "verify:\n  regression_lag_aware: false\n", 1), one("ZOO_REGRESSION_LAG")); err == nil {
		t.Error("twice (verify) accepted")
	}
	if _, err := repairKnobsOn(cfg, env(map[string]string{"ZOO_REGRESSION_LAG": "yes"})); err == nil {
		t.Error("unknown value accepted")
	}
	if sum := gen1EnvSummary(all); !strings.Contains(sum, "ZOO_REGRESSION_LAG=on") || !strings.Contains(sum, "ZOO_REVERT_NETWORK_FIELDS=on") || !strings.Contains(sum, "ZOO_REVERT_UPSTREAM=on") || !strings.Contains(sum, "ZOO_REVERT_RECENT_COMMIT=on") {
		t.Errorf("summary %s", sum)
	}
}
