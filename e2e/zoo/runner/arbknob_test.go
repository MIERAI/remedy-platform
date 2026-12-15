package main

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestArbitrationKnob(t *testing.T) {
	base := "state: /w/s/state\nlanguage: zh\n"
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == "ZOO_ARBITRATION" {
				return v
			}
			return ""
		}
	}
	for _, v := range []string{"", "  "} {
		if got, err := arbitrationOn(base, env(v)); err != nil || got != base {
			t.Fatalf("ZOO_ARBITRATION=%q changed the config: %q %v", v, got, err)
		}
	}
	got, err := arbitrationOn(base, env("conservative"))
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Pipeline struct {
			Arbitration string `yaml:"arbitration"`
		} `yaml:"pipeline"`
	}
	if err := yaml.Unmarshal([]byte(got), &c); err != nil || c.Pipeline.Arbitration != "conservative" || !strings.HasPrefix(got, base) {
		t.Fatalf("conservative: %q %+v %v", got, c, err)
	}
	if _, err := arbitrationOn(got, env("first")); err == nil {
		t.Fatal("a second pipeline: section accepted")
	}
	if _, err := arbitrationOn(base, env("majority")); err == nil {
		t.Fatal("ZOO_ARBITRATION=majority accepted")
	}
}
