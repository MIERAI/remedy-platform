package server

import (
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/cascade"
)

// intake.merge / intake.storm: off = no policy of its own (the loop builds its default per round, as before); an empty
// block = the documented defaults; negative values refused.
func TestIntakeBatchingConfig(t *testing.T) {
	o := Options{Cascade: CascadeConfig{}.options(), Settle: time.Minute, ReportOnly: true}
	if p := (&Config{}).batchingPolicy(o); p != nil {
		t.Fatalf("off: %+v", p)
	}
	var c Config
	if err := yaml.Unmarshal([]byte("intake:\n  merge: {}\n  storm: {}\n"), &c); err != nil {
		t.Fatal(err)
	}
	if err := c.checkIntakeBatching(); err != nil {
		t.Fatal(err)
	}
	p := c.batchingPolicy(o)
	if p == nil || p.Reflap != 15*time.Minute || p.Storm == nil || p.Cascade != o.Cascade || p.Settle != time.Minute || !p.ReportOnly {
		t.Fatalf("defaults: %+v", p)
	}
	if s := p.Storm.Opt; s != (cascade.StormOptions{Threshold: 20, Window: 2 * time.Minute, Collect: 30 * time.Second, MaxPerRound: 10, Quiet: 10 * time.Minute}) {
		t.Errorf("storm defaults %+v", s)
	}
	var m Config
	if err := yaml.Unmarshal([]byte("intake:\n  merge: {reflap_window: 5m}\n"), &m); err != nil {
		t.Fatal(err)
	}
	if p := m.batchingPolicy(o); p == nil || p.Reflap != 5*time.Minute || p.Storm != nil {
		t.Errorf("merge only: %+v", p)
	}
	for _, bad := range []string{"intake:\n  merge: {reflap_window: -1m}\n", "intake:\n  storm: {threshold: -1}\n", "intake:\n  storm: {collect: -1s}\n"} {
		var b Config
		if err := yaml.Unmarshal([]byte(bad), &b); err != nil {
			t.Fatal(err)
		}
		if err := b.checkIntakeBatching(); err == nil || !strings.Contains(err.Error(), "intake.") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}
