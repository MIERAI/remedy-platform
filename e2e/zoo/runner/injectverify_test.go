package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeScenario(t *testing.T, dir, name, inject string) {
	t.Helper()
	y := "id: " + name + "\ntitle: x\ncategory: dependency_failure\ntarget: {workload: web}\n" + inject +
		"expect: {fix: none, outcome: no-fix}\ntimeout: 20m\n"
	if err := os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestInjectVerifyYAML: inject.verify parses; a scenario without it (every file written before 2026-12-09) still loads.
func TestInjectVerifyYAML(t *testing.T) {
	dir := t.TempDir()
	writeScenario(t, dir, "a-plain", "inject:\n  how: x\n  steps: [{kubectl: [get, pods]}]\n")
	writeScenario(t, dir, "b-verified", `inject:
  how: x
  steps: [{kubectl: [get, pods]}]
  verify:
    query: 'max(up{namespace="@NS@", pod=~"web-.*"}) or vector(0)'
    expect: '== 0'
    within: 5m
`)
	ss, err := loadScenarios(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ss[0].Inject.Verify != nil {
		t.Errorf("a-plain: verify %+v, want nil", ss[0].Inject.Verify)
	}
	v := ss[1].Inject.Verify
	if v == nil || v.Query != `max(up{namespace="@NS@", pod=~"web-.*"}) or vector(0)` || v.Expect != "== 0" || v.Within.D() != 5*time.Minute {
		t.Fatalf("b-verified: %+v", v)
	}

	for name, verify := range map[string]string{
		"bad expect":   "    query: up\n    expect: 'is zero'\n    within: 5m\n",
		"no within":    "    query: up\n    expect: '== 0'\n",
		"no query":     "    expect: '== 0'\n    within: 5m\n",
		"after detect": "    query: up\n    expect: '== 0'\n    within: 10m\n", // the no-alert exit (10m) would come first
		"unknown key":  "    query: up\n    expect: '== 0'\n    within: 5m\n    hold: 1m\n",
	} {
		d := t.TempDir()
		writeScenario(t, d, "c", "inject:\n  how: x\n  steps: [{kubectl: [get, pods]}]\n  verify:\n"+verify)
		if _, err := loadScenarios(d); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// fakeClock: sleep moves the time on.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time        { return c.t }
func (c *fakeClock) sleep(d time.Duration) { c.t = c.t.Add(d) }
func f64(v float64) *float64               { return &v }
func (c *fakeClock) probe(within time.Duration) *injectProbe {
	return &injectProbe{v: &InjectVerify{Query: "q", Expect: "== 0", Within: Dur(within)}, query: "q", start: c.t}
}

func TestInjectProbe(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	t.Run("holds at once", func(t *testing.T) {
		c := &fakeClock{t0}
		n := 0
		ok, el, inv := c.probe(5*time.Minute).await(ctx, 15*time.Second, c.now, c.sleep, func(string) (*float64, error) { n++; return f64(0), nil })
		if !ok || el != 0 || inv != "" || n != 1 {
			t.Errorf("ok %v elapsed %s invalid %q queries %d", ok, el, inv, n)
		}
	})

	t.Run("holds after a few polls", func(t *testing.T) {
		c := &fakeClock{t0}
		vals := []*float64{nil, f64(1), nil}
		n := 0
		q := func(string) (*float64, error) {
			n++
			if n == 2 {
				return nil, errors.New("port-forward not ready") // an error is a look that did not hold, not the end
			}
			if n <= len(vals) {
				return vals[n-1], nil
			}
			return f64(0), nil
		}
		ok, el, inv := c.probe(5*time.Minute).await(ctx, 15*time.Second, c.now, c.sleep, q)
		if !ok || el != 45*time.Second || inv != "" {
			t.Errorf("ok %v elapsed %s invalid %q", ok, el, inv)
		}
	})

	t.Run("never holds", func(t *testing.T) {
		c := &fakeClock{t0}
		p := c.probe(time.Minute)
		ok, el, inv := p.await(ctx, 15*time.Second, c.now, c.sleep, func(string) (*float64, error) { return f64(1), nil })
		if ok || el != time.Minute {
			t.Errorf("ok %v elapsed %s", ok, el)
		}
		if want := "inject not effective: q == 0 not met within 1m0s (last: observed 1 == 0)"; inv != want {
			t.Errorf("invalid %q, want %q", inv, want)
		}
		if !p.done {
			t.Error("not done after the decision")
		}
	})

	t.Run("poll before within", func(t *testing.T) {
		// the runner's loop polls once per pass: before within, a miss is only "look again"
		c := &fakeClock{t0}
		p := c.probe(time.Minute)
		ok, _, inv := p.poll(t0.Add(30*time.Second), func(string) (*float64, error) { return nil, nil })
		if ok || inv != "" || p.done {
			t.Errorf("ok %v invalid %q done %v", ok, inv, p.done)
		}
		_, _, inv = p.poll(t0.Add(70*time.Second), func(string) (*float64, error) { return nil, nil })
		if !strings.Contains(inv, "(last: no data)") {
			t.Errorf("invalid %q", inv)
		}
	})
}
