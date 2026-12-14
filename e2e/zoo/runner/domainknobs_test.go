package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/server"
)

func TestDomainKnob(t *testing.T) {
	dir := t.TempDir()
	repo, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	cfg := zooTemplate(t, dir)
	v03, err := vocabOn(cfg, env(map[string]string{"ZOO_VOCAB": "v0.3"}))
	if err != nil {
		t.Fatal(err)
	}
	// off / unset: byte for byte
	for _, m := range []map[string]string{nil, {"ZOO_DOMAIN": "off"}, {"ZOO_DOMAIN": " "}} {
		if got, err := domainOn(v03, env(m), repo); err != nil || got != v03 {
			t.Fatalf("off changed the config: %v", err)
		}
	}
	for v, triage := range map[string]bool{"on": true, "all": false} {
		got, err := domainOn(v03, env(map[string]string{"ZOO_DOMAIN": v}), repo)
		if err != nil || !strings.HasPrefix(got, v03) || !strings.Contains(got[len(v03):], "domain: {triage: ") {
			t.Fatalf("%s: %v\n%s", v, err, got[len(v03):])
		}
		p := filepath.Join(dir, "remedy-"+v+".yaml")
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		c, err := server.LoadConfig(p)
		if err != nil || c.Domain == nil || c.Domain.Triage != triage || strings.Join(c.Domain.Experts, ",") != "node,lookalike" {
			t.Fatalf("%s load: %v %+v", v, err, c)
		}
	}
	for name, c := range map[string]struct {
		cfg string
		v   string
	}{
		"unknown value": {v03, "yes"},
		"without v0.3":  {cfg, "on"},
		"domain twice":  {v03 + "domain: {experts: [code]}\n", "on"},
	} {
		if _, err := domainOn(c.cfg, env(map[string]string{"ZOO_DOMAIN": c.v}), repo); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
