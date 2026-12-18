package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/server"
)

const allowV3 = "needs_human: false\nrules: []\ndefault: ['*']\nmitigations: ['*']\n"

// ZOO_LIVE_ACTIONS / ZOO_FREE_REPAIR: unset / off = as rendered; on adds a section the platform loads on the zoo
// template (synthetic data) with the v3 allow-list; both at once, or an unknown value, is refused.
func TestFullPowerKnobs(t *testing.T) {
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
		if got, err := fullPowerOn(cfg, env(map[string]string{"ZOO_LIVE_ACTIONS": v, "ZOO_FREE_REPAIR": v}), "/w", "storefront-zoo"); err != nil || got != cfg {
			t.Fatalf("%q: as rendered (err %v)", v, err)
		}
	}
	allow, err := actionAllowOn(cfg, env(map[string]string{"ZOO_ACTION_ALLOW": "/f"}), func(string) ([]byte, error) { return []byte(allowV3), nil })
	if err != nil {
		t.Fatal(err)
	}
	c := load(must2(fullPowerOn(allow, env(map[string]string{"ZOO_LIVE_ACTIONS": "on"}), "/w", "storefront-zoo")))
	if l := c.LiveActions; l == nil || l.Namespace != "storefront-zoo" || l.Kubeconfig != "/w/kubeconfig" || !l.ExecEvidence || c.FreeRepair != nil {
		t.Errorf("live: %+v", c.LiveActions)
	}
	c = load(must2(fullPowerOn(allow, env(map[string]string{"ZOO_FREE_REPAIR": "on"}), "/w", "storefront-zoob")))
	if f := c.FreeRepair; f == nil || f.Namespace != "storefront-zoob" || f.Repo != "/w/gitops" || f.ForeignNamespaces == "" || f.Steps != 20 {
		t.Errorf("free: %+v", c.FreeRepair)
	}
	for _, e := range []map[string]string{{"ZOO_LIVE_ACTIONS": "on", "ZOO_FREE_REPAIR": "on"}, {"ZOO_LIVE_ACTIONS": "yes"}} {
		if _, err := fullPowerOn(cfg, env(e), "/w", "ns"); err == nil {
			t.Errorf("%v: accepted", e)
		}
	}
}

func TestContaminationMarker(t *testing.T) {
	dir := t.TempDir()
	if contamination(dir) != "" {
		t.Fatal("no marker: clean")
	}
	_ = os.WriteFile(filepath.Join(dir, "contaminated"), []byte("p@1\tother lane's namespace storefront-zoob\np@1\thost path /etc\n"), 0o644)
	if got := contamination(dir); !strings.Contains(got, "storefront-zoob") || !strings.Contains(got, "/etc") {
		t.Errorf("%q", got)
	}
}
