package main

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestTraceKnob(t *testing.T) {
	base := "state: /w/s/state\nlanguage: zh\n"
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == "ZOO_TRACE" {
				return v
			}
			return ""
		}
	}
	for _, v := range []string{"", "off", " off "} {
		if got, err := traceOn(base, env(v), "/w/s"); err != nil || got != base {
			t.Fatalf("ZOO_TRACE=%q changed the config: %q %v", v, got, err)
		}
	}
	got, err := traceOn(base, env("on"), "/w/s")
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Trace struct {
			Enabled bool   `yaml:"enabled"`
			Dir     string `yaml:"dir"`
		} `yaml:"trace"`
	}
	if err := yaml.Unmarshal([]byte(got), &c); err != nil || !c.Trace.Enabled || c.Trace.Dir != "/w/s/traces" || !strings.HasPrefix(got, base) {
		t.Fatalf("on: %q %+v %v", got, c, err)
	}
	if _, err := traceOn(got, env("on"), "/w/s"); err == nil {
		t.Fatal("a second trace: section accepted")
	}
	if _, err := traceOn(base, env("yes"), "/w/s"); err == nil {
		t.Fatal("ZOO_TRACE=yes accepted")
	}
}
