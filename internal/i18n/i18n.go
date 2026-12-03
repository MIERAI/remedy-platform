// Package i18n: the language of every user-facing text the platform generates (incident reports, PR
// titles and bodies, issue drafts, runbook drafts, zoo summaries, diagnosis reasons). One catalog
// (catalog.go) holds every message in every supported language; zh is the default and the reference.
//
// The language is process-wide: remedy.yaml `language` (server.Load calls Set), else the environment
// variable REMEDY_LANGUAGE (fixer plugins and the zoo runner inherit it), else zh. Model-written prose is
// not translated; the AI prompt only asks the model to write its free text in the configured language.
package i18n

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
)

// Lang: a supported output language.
type Lang string

const (
	ZH Lang = "zh" // default (the reference text)
	JA Lang = "ja"
	EN Lang = "en"
)

// EnvVar: the environment variable that carries the language to child processes (fixer plugins).
const EnvVar = "REMEDY_LANGUAGE"

// Langs: every supported language, the default first.
var Langs = []Lang{ZH, JA, EN}

var current atomic.Pointer[Lang] // nil = from the environment

// Parse: "zh" / "ja" / "en" (case-insensitive, "zh-CN" / "ja-JP" / "en-US" accepted); "" = the default.
func Parse(s string) (Lang, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.IndexAny(s, "-_"); i > 0 {
		s = s[:i]
	}
	switch s {
	case "":
		return ZH, nil
	case "zh", "ja", "en":
		return Lang(s), nil
	}
	return ZH, fmt.Errorf("language %q is not supported (zh, ja, en)", s)
}

// Set: the language of this process; it is also exported as REMEDY_LANGUAGE so fixer plugins (child
// processes) write in the same language.
func Set(l Lang) {
	current.Store(&l)
	_ = os.Setenv(EnvVar, string(l))
}

// Use: set l for the duration of a test (or any scoped use); the returned func restores the previous state.
func Use(l Lang) (restore func()) {
	prev := current.Load()
	env, had := os.LookupEnv(EnvVar)
	Set(l)
	return func() {
		current.Store(prev)
		if had {
			_ = os.Setenv(EnvVar, env)
		} else {
			_ = os.Unsetenv(EnvVar)
		}
	}
}

// Current: the language in effect.
func Current() Lang {
	if p := current.Load(); p != nil {
		return *p
	}
	if l, err := Parse(os.Getenv(EnvVar)); err == nil {
		return l
	}
	return ZH
}

// Explicit: the language was configured (remedy.yaml or REMEDY_LANGUAGE), not just the default. The AI
// prompt carries a language instruction only then, so an unconfigured setup sends the same prompt as before.
func Explicit() (Lang, bool) {
	if p := current.Load(); p != nil {
		return *p, true
	}
	if v := os.Getenv(EnvVar); v != "" {
		if l, err := Parse(v); err == nil {
			return l, true
		}
	}
	return ZH, false
}

// Name: the language's name in English (for model prompts).
func (l Lang) Name() string {
	switch l {
	case JA:
		return "Japanese"
	case EN:
		return "English"
	}
	return "Chinese (Simplified)"
}

// T: the message key in the current language, formatted with args (fmt verbs) when args are given.
func T(key string, args ...any) string { return In(Current(), key, args...) }

// In: the message key in language l (falls back to zh). An unknown key returns "!key!" so a missing
// entry is visible; TestCatalogKeysUsed makes it a test failure.
func In(l Lang, key string, args ...any) string {
	e, ok := catalog[key]
	if !ok {
		return "!" + key + "!"
	}
	s := e.get(l)
	if len(args) == 0 {
		return s
	}
	return fmt.Sprintf(s, args...)
}

// Lookup: the message key in the current language; false when the catalog has no such key (for keys built
// from data, e.g. "symptom." + kind).
func Lookup(key string) (string, bool) {
	e, ok := catalog[key]
	if !ok {
		return "", false
	}
	return e.get(Current()), true
}

// All: the message key in every language (for parsers that read reports written in any language).
func All(key string) []string {
	e := catalog[key]
	var out []string
	seen := map[string]bool{}
	for _, l := range Langs {
		if s := e.get(l); s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// Rule: the translation of a rule's text field (cause, fix.title, fix.body, mitigation.why) for the
// current language; the rule file's own text (zh) when the language is zh or the catalog has none.
func Rule(id, field, fallback string) string {
	l := Current()
	if l == ZH {
		return fallback
	}
	if e, ok := rules[id+"."+field]; ok {
		if s := e.get(l); s != "" {
			return s
		}
	}
	return fallback
}

// entry: one message in every language.
type entry struct{ zh, ja, en string }

func (e entry) get(l Lang) string {
	switch l {
	case JA:
		if e.ja != "" {
			return e.ja
		}
	case EN:
		if e.en != "" {
			return e.en
		}
	}
	return e.zh
}
