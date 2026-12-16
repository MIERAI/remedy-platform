package intake

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MIERAI/remedy-platform/internal/regress"
)

// DeadLetters: what intake drops, made visible (A5 intake design v0.1 §2.3, the intake part; switch dead_letter).
//
//   - a push that is not an Alertmanager payload (Alertmanager does not retry a 4xx: without this it is gone) → one
//     line in File: time, reason, length, a hash and at most ExcerptMax bytes of the body with secret values hidden —
//     never the body itself — and remedy_intake_dead_letters_total{reason}
//   - an alert no mapping rule matches (normal filtering, not a dead letter) → remedy_intake_unmapped_total{alertname}
//     and the names of each round (Round, the top 10). An alert an `ignore` rule drops is configured, not counted. One
//     occurrence (alert + start) is counted once, however often the scanner sees it or Alertmanager re-sends it.
//
// A nil *DeadLetters does nothing (the switch off: intake as before).
type DeadLetters struct {
	File string           // "" = count only
	Now  func() time.Time // nil = time.Now

	mu          sync.Mutex
	unmapped    map[string]int64 // alertname → occurrences (metric)
	round       map[string]int   // alertname → occurrences since the last Round
	unseen      map[string]int64 // alertname → alerts that fired and cleared between two scans (metric)
	roundUnseen map[string]int   // … since the last RoundUnseen
	letters     map[string]int64 // reason → dead letters (metric)
	writeErrors int64
	seen        map[string]time.Time // occurrence key → last seen
}

// Dead-letter reasons.
const (
	ReasonUnparseable = "unparseable" // not JSON / not the payload shape
	ReasonTooLarge    = "too-large"   // over the body limit, or unreadable
)

const (
	// ExcerptMax: the most bytes of a dropped body kept in the dead-letter file (after hiding secret values).
	ExcerptMax = 512
	// maxNames: distinct alertname label values of the unmapped metric; the rest are counted as "_other" (alert
	// names come from outside: the metric must stay bounded).
	maxNames   = 200
	otherName  = "_other"
	seenTTL    = time.Hour
	seenMax    = 50000
	roundTopN  = 10
	letterMode = 0o600
)

// DeadLetter: one line of the dead-letter file.
type DeadLetter struct {
	At      time.Time `json:"at"`
	Reason  string    `json:"reason"`
	Error   string    `json:"error,omitempty"`
	Length  int       `json:"length"`
	SHA256  string    `json:"sha256"`  // of the whole body: repeats of one bad sender show as one hash
	Excerpt string    `json:"excerpt"` // ≤ ExcerptMax bytes, secret values hidden
}

// NameCount: one alert name and its occurrences.
type NameCount struct {
	Name  string
	Count int
}

func (d *DeadLetters) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

// jsonSecretRe: a JSON member whose key names a secret ("password": "x") — regress.RedactText covers YAML / text
// lines, tokens, URL credentials and PEM keys, not a one-line JSON object.
var jsonSecretRe = regexp.MustCompile(`(?i)("[^"]*(?:PASSWORD|PASSWD|SECRET|TOKEN|API_?KEY|ACCESS_?KEY|PRIVATE_?KEY|CREDENTIAL|AUTH_?KEY|AUTHORIZATION|COOKIE)[^"]*"\s*:\s*)("(?:[^"\\]|\\.)*"?|[^,}\]\s]+)`)

// Excerpt: the start of body, secret values hidden, at most ExcerptMax bytes (cut at a rune boundary). The whole body is
// redacted first, so a secret that crosses the cut is hidden too.
func Excerpt(body []byte) string {
	s := strings.ToValidUTF8(string(body), "?")
	s = jsonSecretRe.ReplaceAllString(s, "${1}\""+regress.Redacted+"\"")
	s = regress.RedactText(s)
	if len(s) <= ExcerptMax {
		return s
	}
	cut := ExcerptMax
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Dropped records a push intake could not take. The body is not kept: only its length, hash and Excerpt.
func (d *DeadLetters) Dropped(reason string, body []byte, cause error) {
	if d == nil {
		return
	}
	h := sha256.Sum256(body)
	l := DeadLetter{At: d.now(), Reason: reason, Length: len(body), SHA256: hex.EncodeToString(h[:8]), Excerpt: Excerpt(body)}
	if cause != nil {
		l.Error = Excerpt([]byte(cause.Error()))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.letters == nil {
		d.letters = map[string]int64{}
	}
	d.letters[reason]++
	if d.File == "" {
		return
	}
	if err := appendLine(d.File, l); err != nil {
		d.writeErrors++
	}
}

func appendLine(path string, l DeadLetter) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, letterMode)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Unmapped counts an alert no rule maps: once per occurrence (source + labels + start).
func (d *DeadLetters) Unmapped(source string, labels map[string]string, startsAt time.Time) {
	if d == nil {
		return
	}
	key := source + "\x00" + labelKey(labels) + "\x00" + startsAt.UTC().Format(time.RFC3339)
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seen == nil {
		d.seen, d.unmapped, d.round = map[string]time.Time{}, map[string]int64{}, map[string]int{}
	}
	_, dup := d.seen[key]
	d.seen[key] = now
	if dup {
		return
	}
	if len(d.seen) > seenMax {
		d.prune(now)
	}
	name := labels["alertname"]
	if _, known := d.unmapped[name]; !known && len(d.unmapped) >= maxNames {
		name = otherName
	}
	d.unmapped[name]++
	d.round[name]++
}

// prune: forget occurrences not seen for seenTTL (all of them if that is not enough). Under mu.
func (d *DeadLetters) prune(now time.Time) {
	for k, at := range d.seen {
		if now.Sub(at) > seenTTL {
			delete(d.seen, k)
		}
	}
	if len(d.seen) > seenMax {
		clear(d.seen)
	}
}

// Unseen counts a mapped alert that fired and cleared between two scans of the alert scanner (Alerts.unseen: once per
// occurrence).
func (d *DeadLetters) Unseen(labels map[string]string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.unseen == nil {
		d.unseen, d.roundUnseen = map[string]int64{}, map[string]int{}
	}
	name := labels["alertname"]
	if _, known := d.unseen[name]; !known && len(d.unseen) >= maxNames {
		name = otherName
	}
	d.unseen[name]++
	d.roundUnseen[name]++
}

// RoundUnseen: like Round, for the alerts never seen by a scan.
func (d *DeadLetters) RoundUnseen() []NameCount {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return top(d.roundUnseen)
}

// Round: the unmapped alert names since the last call, most frequent first (ties by name), at most 10; resets them.
func (d *DeadLetters) Round() []NameCount {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prune(d.now())
	return top(d.round)
}

// top: the most frequent names (ties by name), at most roundTopN; clears m. Under mu.
func top(m map[string]int) []NameCount {
	out := make([]NameCount, 0, len(m))
	for n, c := range m {
		out = append(out, NameCount{n, c})
	}
	clear(m)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > roundTopN {
		out = out[:roundTopN]
	}
	return out
}

// WriteMetrics: the counters in the Prometheus text format.
func (d *DeadLetters) WriteMetrics(w io.Writer) error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	var b strings.Builder
	b.WriteString("# HELP remedy_intake_unmapped_total Alerts no intake mapping rule matches (one per occurrence).\n# TYPE remedy_intake_unmapped_total counter\n")
	for _, n := range sortedKeys(d.unmapped) {
		fmt.Fprintf(&b, "remedy_intake_unmapped_total{alertname=%q} %d\n", n, d.unmapped[n])
	}
	b.WriteString("# HELP remedy_intake_dead_letters_total Pushes intake could not take, written to the dead-letter file.\n# TYPE remedy_intake_dead_letters_total counter\n")
	for _, r := range sortedKeys(d.letters) {
		fmt.Fprintf(&b, "remedy_intake_dead_letters_total{reason=%q} %d\n", r, d.letters[r])
	}
	b.WriteString("# HELP remedy_intake_unseen_total Mapped alerts that fired and cleared between two scans (no incident).\n# TYPE remedy_intake_unseen_total counter\n")
	for _, n := range sortedKeys(d.unseen) {
		fmt.Fprintf(&b, "remedy_intake_unseen_total{alertname=%q} %d\n", n, d.unseen[n])
	}
	fmt.Fprintf(&b, "# HELP remedy_intake_dead_letter_write_errors_total Dead letters counted but not written to the file.\n# TYPE remedy_intake_dead_letter_write_errors_total counter\nremedy_intake_dead_letter_write_errors_total %d\n", d.writeErrors)
	d.mu.Unlock()
	_, err := io.WriteString(w, b.String())
	return err
}

func sortedKeys(m map[string]int64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
