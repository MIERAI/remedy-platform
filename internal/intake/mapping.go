// Package intake turns external signals into symptom/v1: firing alerts read from Prometheus (scanner),
// Alertmanager webhooks, and periodic reviews of factory APIs (design §7 intake).
package intake

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// AlertRule maps one alert to a symptom kind. Rules are tried in order; the first whose alert name and
// label matchers (regular expressions, fully anchored) match wins. A missing label matches as "", so
// {slo_probe: ".+"} means "the label is present".
type AlertRule struct {
	Alert string            `yaml:"alert,omitempty"` // alertname: exact name or anchored regexp (empty = any alert)
	Match map[string]string `yaml:"match,omitempty"` // label → regexp, e.g. {sli: ".*latency.*"}
	Kind  string            `yaml:"kind,omitempty"`  // symptom kind, e.g. hotkey-skew, latency-burn
	// Ignore: alerts matching this rule are not symptoms (Watchdog, another team's alerts, ...).
	Ignore bool `yaml:"ignore,omitempty"`
	// Target: which labels carry the target for this alert (default: the mapping's target labels).
	Target *TargetLabels `yaml:"target,omitempty"`
	// NamePattern: an anchored regexp with one capture group applied to the target name, e.g.
	// '(.+)-[0-9]+' turns the Job offsite-backup-29930117 into its CronJob offsite-backup, so every
	// failed run lands on one incident. A name that does not match is kept as it is.
	NamePattern string `yaml:"name_pattern,omitempty"`
}

// TargetLabels says which alert labels carry the target's identity. Each entry is a list of label names
// tried in order (first non-empty wins).
type TargetLabels struct {
	API       []string `yaml:"api,omitempty"`
	Namespace []string `yaml:"namespace,omitempty"`
	Name      []string `yaml:"name,omitempty"`
}

// Dedupe modes for the fingerprint.
const (
	DedupeAlert = "alert" // alertname + target (default): each alert is its own incident
	DedupeKind  = "kind"  // symptom kind + target: alerts of the same kind on the same target share an incident
)

// MappingConfig: the intake mapping (remedy.yaml intake.alerts).
type MappingConfig struct {
	Rules []AlertRule `yaml:"rules"`
	// Presets: built-in rule lists (see Presets) tried after Rules, in the order given.
	Presets []string     `yaml:"presets,omitempty"`
	Target  TargetLabels `yaml:"target,omitempty"`
	Dedupe  string       `yaml:"dedupe,omitempty"` // alert | kind
	Default string       `yaml:"default_kind,omitempty"`
	// Identity: more labels that tell problems on one target apart (default: slo — one incident per SLO,
	// not per burn window).
	Identity []string `yaml:"identity,omitempty"`
}

// Mapper applies a MappingConfig.
type Mapper struct {
	cfg   MappingConfig
	rules []compiledRule
}

type compiledRule struct {
	AlertRule
	alert *regexp.Regexp
	re    map[string]*regexp.Regexp
	name  *regexp.Regexp
}

// DefaultTargetLabels: what factory and slo-platform alerts carry.
var DefaultTargetLabels = TargetLabels{
	API:       []string{"api"},
	Namespace: []string{"namespace", "exported_namespace"},
	Name:      []string{"workload", "deployment", "service", "app", "job"},
}

// NewMapper validates the config.
func NewMapper(cfg MappingConfig) (*Mapper, error) {
	if cfg.Target.API == nil && cfg.Target.Namespace == nil && cfg.Target.Name == nil {
		cfg.Target = DefaultTargetLabels
	}
	if cfg.Identity == nil {
		cfg.Identity = []string{"slo"}
	}
	switch cfg.Dedupe {
	case "":
		cfg.Dedupe = DedupeAlert
	case DedupeAlert, DedupeKind:
	default:
		return nil, fmt.Errorf("intake: dedupe %q (want alert | kind)", cfg.Dedupe)
	}
	m := &Mapper{cfg: cfg}
	rules := append([]AlertRule(nil), cfg.Rules...)
	for _, p := range cfg.Presets {
		pr, ok := Presets[p]
		if !ok {
			return nil, fmt.Errorf("intake: unknown preset %q (have: %s)", p, strings.Join(PresetNames(), ", "))
		}
		rules = append(rules, pr...)
	}
	for i, r := range rules {
		if r.Kind == "" && !r.Ignore {
			return nil, fmt.Errorf("intake: rule %d (%s): kind (or ignore: true) is required", i, r.Alert)
		}
		if r.Alert == "" && len(r.Match) == 0 {
			return nil, fmt.Errorf("intake: rule %d: alert or match is required", i)
		}
		c := compiledRule{AlertRule: r, re: map[string]*regexp.Regexp{}}
		if r.Alert != "" {
			re, err := regexp.Compile("^(?:" + r.Alert + ")$")
			if err != nil {
				return nil, fmt.Errorf("intake: rule %d: alert %q: %w", i, r.Alert, err)
			}
			c.alert = re
		}
		if r.NamePattern != "" {
			re, err := regexp.Compile("^(?:" + r.NamePattern + ")$")
			if err != nil || re.NumSubexp() < 1 {
				return nil, fmt.Errorf("intake: rule %d (%s): name_pattern %q needs a valid regexp with one capture group", i, r.Alert, r.NamePattern)
			}
			c.name = re
		}
		for k, v := range r.Match {
			re, err := regexp.Compile("^(?:" + v + ")$")
			if err != nil {
				return nil, fmt.Errorf("intake: rule %d (%s): match %s: %w", i, r.Alert, k, err)
			}
			c.re[k] = re
		}
		m.rules = append(m.rules, c)
	}
	return m, nil
}

// match returns the first rule matching the labels (nil = none).
func (m *Mapper) match(labels map[string]string) *compiledRule {
	name := labels["alertname"]
	for i := range m.rules {
		r := &m.rules[i]
		if r.alert != nil && !r.alert.MatchString(name) {
			continue
		}
		ok := true
		for k, re := range r.re {
			if !re.MatchString(labels[k]) {
				ok = false
				break
			}
		}
		if ok {
			return r
		}
	}
	return nil
}

// Kind returns the symptom kind for an alert's labels ("" = not ours, ignore).
func (m *Mapper) Kind(labels map[string]string) string {
	k, _ := m.kind(labels)
	return k
}

func (m *Mapper) kind(labels map[string]string) (string, *compiledRule) {
	r := m.match(labels)
	switch {
	case r == nil:
		return m.cfg.Default, nil
	case r.Ignore:
		return "", r
	}
	return r.Kind, r
}

// Unmapped: no rule matches the alert and there is no default kind (an alert an ignore rule drops is mapped: to
// nothing, on purpose).
func (m *Mapper) Unmapped(labels map[string]string) bool {
	return m.match(labels) == nil && m.cfg.Default == ""
}

// Target derives the target from alert labels. Kind: factory-api when an API label is present, else
// k8s-workload when a namespace is, else generic (context providers may refine it).
func (m *Mapper) Target(labels map[string]string) contract.Target {
	_, r := m.kind(labels)
	return m.target(r, labels)
}

func (m *Mapper) target(r *compiledRule, labels map[string]string) contract.Target {
	tl := m.cfg.Target
	if r != nil && r.Target != nil {
		tl = *r.Target
	}
	t := contract.Target{
		API:       first(labels, tl.API),
		Namespace: first(labels, tl.Namespace),
		Name:      first(labels, tl.Name),
	}
	if r != nil && r.name != nil {
		if sm := r.name.FindStringSubmatch(t.Name); sm != nil && sm[1] != "" {
			t.Name = sm[1]
		}
	}
	switch {
	case t.API != "":
		t.Kind = "factory-api"
	case t.Namespace != "":
		t.Kind = "k8s-workload"
	default:
		t.Kind = "generic"
	}
	return t
}

// Symptom builds a symptom from an alert. ok=false when no rule maps the alert.
func (m *Mapper) Symptom(source string, labels, annotations map[string]string, startsAt time.Time, endsAt *time.Time) (contract.Symptom, bool) {
	labels = externalLabels(labels) // internalkeys.go: the platform's facts never come from an alert (rules match on them)
	kind, rule := m.kind(labels)
	if kind == "" {
		return contract.Symptom{}, false
	}
	annotations = external(annotations) // nor its marks
	t := m.target(rule, labels)
	key := labels["alertname"]
	if m.cfg.Dedupe == DedupeKind {
		key = "kind=" + kind
	}
	for _, l := range m.cfg.Identity {
		if v := labels[l]; v != "" {
			key += "," + l + "=" + v
		}
	}
	fp := Fingerprint(key, t)
	ls := map[string]string{}
	for k, v := range labels {
		if k == "__name__" || k == "alertstate" {
			continue
		}
		ls[k] = v
	}
	s := contract.Symptom{
		Schema:      contract.SchemaSymptom,
		ID:          SymptomID(fp, startsAt),
		Fingerprint: fp,
		Kind:        kind,
		Target:      t,
		Source:      source,
		StartsAt:    startsAt.UTC(),
		EndsAt:      endsAt,
		Labels:      ls,
		Annotations: annotations,
	}
	if annotations != nil {
		s.Summary = annotations["summary"]
	}
	if s.Summary == "" {
		s.Summary = fmt.Sprintf("%s firing on %s", labels["alertname"], targetString(t))
	}
	return s, true
}

// Fingerprint: stable over time for the same key on the same target.
func Fingerprint(key string, t contract.Target) string {
	parts := []string{key, t.Kind, t.Namespace, t.Name, t.API}
	if t.API != "" {
		// a factory API is its own identity: alerts that aggregate away namespace / service (e.g.
		// FactoryHotKeyLockWait's sum by (le)) must land on the same incident as those that keep them
		parts = []string{key, "api", t.API}
	}
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	prefix, _, _ := strings.Cut(key, ",")
	return sanitize(prefix) + "/" + hex.EncodeToString(h[:6])
}

// SymptomID: one occurrence of a fingerprint (fingerprint + start time).
func SymptomID(fp string, startsAt time.Time) string {
	h := sha256.Sum256([]byte(fp + "\x00" + startsAt.UTC().Format(time.RFC3339)))
	return "sym-" + startsAt.UTC().Format("20060102") + "-" + hex.EncodeToString(h[:4])
}

func first(labels map[string]string, names []string) string {
	for _, n := range names {
		if v := labels[n]; v != "" {
			return v
		}
	}
	return ""
}

func targetString(t contract.Target) string {
	var parts []string
	for _, p := range []string{t.Namespace, t.Name, t.API} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "(no target)"
	}
	return strings.Join(parts, "/")
}

func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == ' ' {
			return '_'
		}
		return r
	}, s)
}

// sortSymptoms gives scanners a deterministic order.
func sortSymptoms(ss []contract.Symptom) {
	sort.Slice(ss, func(i, j int) bool { return ss[i].Fingerprint < ss[j].Fingerprint })
}
