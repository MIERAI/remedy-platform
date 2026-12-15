package server

import (
	"bytes"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
)

// yamlKeys: every key path of t (a struct type) with its kind: "bool" (bool / *bool), "block" (a pointer to a struct:
// nil = off) or "value" (anything else). Maps and slices are leaves; inline structs are flattened.
func yamlKeys(t reflect.Type, prefix string, out map[string]string) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("yaml")
		name, opts, _ := strings.Cut(tag, ",")
		if name == "-" {
			continue
		}
		ft := f.Type
		if strings.Contains(opts, "inline") {
			if ft.Kind() == reflect.Struct {
				yamlKeys(ft, prefix, out)
			}
			continue // the inline map Extra: its keys are walked through extraConfig
		}
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		key := prefix + name
		switch {
		case ft.Kind() == reflect.Bool || (ft.Kind() == reflect.Pointer && ft.Elem().Kind() == reflect.Bool):
			out[key] = "bool"
		case ft.Kind() == reflect.Pointer && ft.Elem().Kind() == reflect.Struct:
			out[key] = "block"
			yamlKeys(ft.Elem(), key+".", out)
		case ft.Kind() == reflect.Struct && ft != reflect.TypeOf(time.Time{}):
			out[key] = "value"
			yamlKeys(ft, key+".", out)
		default:
			out[key] = "value"
		}
	}
}

func configKeys() map[string]string {
	out := map[string]string{}
	yamlKeys(reflect.TypeOf(Config{}), "", out)
	yamlKeys(reflect.TypeOf(extraConfig{}), "", out) // lab.go: top-level keys kept in Extra
	return out
}

// Every boolean key and every block of the server config is registered (Switches) or named as not a switch
// (notSwitches); every registered key exists. A new switch fails here until it has an entry.
func TestSwitchRegistryCoversConfig(t *testing.T) {
	keys := configKeys()
	registered := map[string]string{}
	for _, s := range Switches {
		for _, k := range append([]string{s.Key}, s.Aliases...) {
			if prev, dup := registered[k]; dup {
				t.Errorf("%s registered twice (%s, %s)", k, prev, s.Key)
			}
			registered[k] = s.Key
			if _, ok := keys[k]; !ok {
				t.Errorf("registry: %s is not a key of the server config", k)
			}
			if _, ok := notSwitches[k]; ok {
				t.Errorf("%s is both registered and in notSwitches", k)
			}
		}
	}
	for k := range notSwitches {
		if kind, ok := keys[k]; !ok || kind == "value" {
			t.Errorf("notSwitches: %s is not a block or boolean key of the server config", k)
		}
	}
	for k, kind := range keys {
		if kind == "value" {
			continue
		}
		if _, ok := registered[k]; ok {
			continue
		}
		if _, ok := notSwitches[k]; ok {
			continue
		}
		t.Errorf("%s (%s) is a switch of the server config but not in the switch registry (internal/server/switches.go)", k, kind)
	}
}

// Every entry is well formed: a known status, an owner; unverified ones have an expiry date and an On check.
func TestSwitchEntries(t *testing.T) {
	for _, s := range Switches {
		if s.Owner == "" || s.What == "" {
			t.Errorf("%s: owner and what are required", s.Key)
		}
		switch s.Status {
		case SwitchDefault, SwitchOption:
			if s.Expires != "" {
				t.Errorf("%s: only unverified switches expire", s.Key)
			}
		case SwitchUnverified:
			if _, err := time.Parse(time.DateOnly, s.Expires); err != nil {
				t.Errorf("%s: expiry %q: %v", s.Key, s.Expires, err)
			}
			if s.On == nil {
				t.Errorf("%s: unverified without an On check (the load-time warning)", s.Key)
			}
		default:
			t.Errorf("%s: status %q", s.Key, s.Status)
		}
	}
}

// The expiry gate: an unverified switch past its expiry must be decided — made a default, kept as an option, or
// removed with its code — before the suite passes again.
func TestNoExpiredSwitches(t *testing.T) {
	for _, s := range ExpiredSwitches(time.Now()) {
		t.Errorf("switch %s is unverified and expired on %s: decide it (default / option / remove) in internal/server/switches.go", s.Key, s.Expires)
	}
}

func TestExpiredSwitchesFixedClock(t *testing.T) {
	at := func(s string) time.Time { tm, _ := time.Parse(time.DateOnly, s); return tm }
	if n := len(ExpiredSwitches(at("2026-12-15"))); n != 0 {
		t.Fatalf("2026-12-15: %d expired", n)
	}
	if n := len(ExpiredSwitches(at(unverifiedUntil).Add(23 * time.Hour))); n != 0 {
		t.Fatalf("on the expiry day: %d expired", n)
	}
	n := len(ExpiredSwitches(at("2027-02-01")))
	if n == 0 || n != SwitchCounts()[SwitchUnverified] {
		t.Fatalf("2027-02-01: %d expired, want every unverified switch (%d)", n, SwitchCounts()[SwitchUnverified])
	}
}

// One WARN line per unverified switch the config turns on, naming it and its expiry; none for the default config.
func TestUnverifiedSwitchWarning(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	c, err := loadYAML(t, labBase)
	if err != nil {
		t.Fatal(err)
	}
	c.warnUnverified(log)
	if buf.Len() != 0 {
		t.Fatalf("default config warns:\n%s", buf.String())
	}
	c, err = loadYAML(t, labBase+"verify: {cure: true, trigger: true}\npipeline: {arbitration: conservative}\n"+
		"safety_policy: {version: remedy.policy/v1, repeat: {limit: 2, window: 30m}}\nai: {model: m, sources: [prometheus], samples: 1}\n")
	if err != nil {
		t.Fatal(err)
	}
	c.warnUnverified(log)
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	want := []string{"restart_limit.repeat", "pipeline.arbitration", "verify.cure", "verify.trigger"}
	if len(lines) != len(want) {
		t.Fatalf("%d lines, want %d:\n%s", len(lines), len(want), buf.String())
	}
	for i, w := range want {
		if !strings.Contains(lines[i], "level=WARN") || !strings.Contains(lines[i], "switch="+w) || !strings.Contains(lines[i], "expires="+unverifiedUntil) {
			t.Errorf("line %d: %s, want switch %s", i, lines[i], w)
		}
	}
}

func TestSwitchTable(t *testing.T) {
	out := SwitchTable()
	n := SwitchCounts()
	if n[SwitchDefault]+n[SwitchOption]+n[SwitchUnverified] != len(Switches) {
		t.Fatalf("counts %v", n)
	}
	for _, w := range []string{"# switches: ", "## unverified (20)", "verify.cure  expires 2027-01-31", "gate.op_precision (also [safety_policy.op_precision])"} {
		if !strings.Contains(out, w) {
			t.Errorf("no %q in\n%s", w, out)
		}
	}
}
