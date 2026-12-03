// Package capture: the error-capture source (design §2 scenario B, §8). api-factory writes one
// factory.capture/v1 JSON file per captured request of a compute API (FACTORY_CAPTURE_DIR, see
// api-factory docs/design/capture.md); this package reads that directory, read-only.
//
//   - Scan: one output-violation symptom per (api, violation signature), carrying the latest capture's
//     JSON in Annotations["capture"] (the api-factory fixer's append-example consumes it as is).
//   - Query (port.Source "capture"):
//     capture:count:<api>[:<window>[:<reason>]]  number of captures (Value); window like 30m, 24h, 7d counts
//     only captures whose "at" lies in [At-window, At]; reason filters (output-violation | panic | internal | debug)
//     capture:latest:<api>[:<reason>]           Value = age of the latest capture in seconds; Text = file + reason + violations
//
// Capture files are untrusted input (they hold data read from production): their content is passed on,
// never interpreted as instructions; evidence carries only counts and the short violation text.
package capture

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Name: the source name rules use (`source: capture`).
const Name = "capture"

// Schema: the capture format written by api-factory (fixed; see api-factory docs/design/capture.md §5).
const Schema = "factory.capture/v1"

// Reasons written by api-factory.
const (
	ReasonViolation = "output-violation"
	ReasonPanic     = "panic"
	ReasonInternal  = "internal"
	ReasonDebug     = "debug"
)

// maxFileBytes: larger files are skipped (api-factory caps captures at 2 MiB by default).
const maxFileBytes = 16 << 20

// Capture: the parts of a factory.capture/v1 record this package reads, plus where it came from.
type Capture struct {
	Schema     string   `json:"schema"`
	API        string   `json:"api"`
	RPC        string   `json:"rpc"`
	Reason     string   `json:"reason"`
	At         string   `json:"at"`
	Now        string   `json:"now"`
	Error      string   `json:"error"`
	Violations []string `json:"violations"`
	Masked     []string `json:"masked"`

	File string    `json:"-"` // base name
	Time time.Time `json:"-"` // parsed At
	Raw  string    `json:"-"` // the file content (compact JSON), passed on verbatim
}

// Source reads one capture directory.
type Source struct {
	Dir string
	// Repo: Target.Repo of emitted symptoms (where fixes go); empty = left to context plugins.
	Repo string
	// Skipped: files that could not be read as captures in the last Load (name → reason), for reporting.
	Skipped map[string]string
}

func New(dir string) *Source { return &Source{Dir: dir} }

func (s *Source) Name() string { return Name }

// Load reads every *.json capture in Dir (oldest first). Unreadable or foreign files are skipped and
// listed in s.Skipped, never fatal: one bad file must not hide the others.
func (s *Source) Load() ([]Capture, error) {
	s.Skipped = map[string]string{}
	es, err := os.ReadDir(s.Dir)
	if err != nil {
		return nil, fmt.Errorf("capture dir: %w", err)
	}
	var out []Capture
	for _, e := range es {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		c, err := readFile(filepath.Join(s.Dir, name))
		if err != nil {
			s.Skipped[name] = err.Error()
			continue
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Time.Equal(out[j].Time) {
			return out[i].Time.Before(out[j].Time)
		}
		return out[i].File < out[j].File
	})
	return out, nil
}

func readFile(path string) (Capture, error) {
	info, err := os.Stat(path)
	if err != nil {
		return Capture{}, err
	}
	if info.Size() > maxFileBytes {
		return Capture{}, fmt.Errorf("larger than %d bytes", maxFileBytes)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return Capture{}, err
	}
	return Parse(filepath.Base(path), b)
}

// Parse: one capture file's content.
func Parse(file string, b []byte) (Capture, error) {
	var c Capture
	if err := json.Unmarshal(b, &c); err != nil {
		return Capture{}, fmt.Errorf("not JSON: %w", err)
	}
	if c.Schema != Schema {
		return Capture{}, fmt.Errorf("schema %q, want %s", c.Schema, Schema)
	}
	if c.API == "" || c.Reason == "" {
		return Capture{}, fmt.Errorf("api / reason missing")
	}
	t, err := time.Parse(time.RFC3339, c.At)
	if err != nil {
		return Capture{}, fmt.Errorf("at: %w", err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, b); err != nil {
		return Capture{}, err
	}
	c.File, c.Time, c.Raw = file, t, compact.String()
	return c, nil
}

// reIndex: rows[2].x → rows[].x (the same field in another row is the same problem).
var reIndex = regexp.MustCompile(`\[\d+\]`)

// Signature: the violations without the observed values: "success_rate=1.25 > 1" → "success_rate > 1",
// "status=未指定" → "status=未指定" (the value is the problem), sorted and joined. Same signature = same problem.
func Signature(violations []string) string {
	var parts []string
	for _, v := range violations {
		path, rest, ok := strings.Cut(v, "=")
		if !ok {
			parts = append(parts, v)
			continue
		}
		path = reIndex.ReplaceAllString(path, "[]")
		if _, bound, ok := strings.Cut(rest, " "); ok {
			parts = append(parts, path+" "+bound)
		} else {
			parts = append(parts, path+"="+rest) // NaN / ±Inf / 未指定: no bound, the value itself
		}
	}
	sort.Strings(parts)
	parts = compactStrings(parts)
	return strings.Join(parts, "; ")
}

func compactStrings(s []string) []string {
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// Fingerprint: api + violation signature.
func Fingerprint(api string, violations []string) string {
	h := sha256.Sum256([]byte(api + "\x00" + Signature(violations)))
	return "output-violation/" + api + "/" + hex.EncodeToString(h[:6])
}

// Scan: output-violation symptoms, one per fingerprint: StartsAt = the first capture, the annotation
// "capture" = the latest capture's JSON. Other reasons (panic / internal / debug) are answered by Query
// but do not become symptoms here.
func (s *Source) Scan(_ context.Context) ([]contract.Symptom, error) {
	cs, err := s.Load()
	if err != nil {
		return nil, err
	}
	type group struct {
		first, last Capture
		n           int
	}
	groups := map[string]*group{}
	var order []string
	for _, c := range cs {
		if c.Reason != ReasonViolation || len(c.Violations) == 0 {
			continue
		}
		fp := Fingerprint(c.API, c.Violations)
		g := groups[fp]
		if g == nil {
			g = &group{first: c}
			groups[fp] = g
			order = append(order, fp)
		}
		g.last = c
		g.n++
	}
	out := make([]contract.Symptom, 0, len(order))
	for _, fp := range order {
		g := groups[fp]
		c := g.last
		out = append(out, contract.Symptom{
			Schema:      contract.SchemaSymptom,
			ID:          "capture-" + strings.TrimSuffix(c.File, ".json"),
			Fingerprint: fp,
			Kind:        "output-violation",
			Target:      contract.Target{Kind: "factory-api", API: c.API, Repo: s.Repo},
			Source:      Name,
			StartsAt:    g.first.Time,
			Summary:     fmt.Sprintf("%s 的输出违反了设计书的约束: %s(%d 次)", c.API, strings.Join(c.Violations, "; "), g.n),
			Labels:      map[string]string{"capture_reason": c.Reason, "rpc": c.RPC},
			Annotations: map[string]string{
				"capture":      c.Raw,
				"capture_file": c.File,
				"violations":   Signature(c.Violations),
				"count":        strconv.Itoa(g.n),
			},
		})
	}
	return out, nil
}

// Query answers capture:count:… and capture:latest:… (see the package comment).
func (s *Source) Query(_ context.Context, q port.Query) (port.Result, error) {
	parts := strings.Split(q.Expr, ":")
	if len(parts) < 3 || parts[0] != Name || parts[2] == "" {
		return port.Result{}, fmt.Errorf("capture: query %q: want capture:count:<api>[:<window>[:<reason>]] or capture:latest:<api>[:<reason>]", q.Expr)
	}
	at := q.At
	if at.IsZero() {
		at = time.Now()
	}
	cs, err := s.Load()
	if err != nil {
		return port.Result{}, err
	}
	api := parts[2]
	switch parts[1] {
	case "count":
		var window time.Duration
		reason := ""
		if len(parts) > 3 && parts[3] != "" {
			if window, err = ParseWindow(parts[3]); err != nil {
				return port.Result{}, fmt.Errorf("capture: query %q: %w", q.Expr, err)
			}
		}
		if len(parts) > 4 {
			reason = parts[4]
		}
		if len(parts) > 5 {
			return port.Result{}, fmt.Errorf("capture: query %q: too many parts", q.Expr)
		}
		n := 0
		for _, c := range cs {
			if c.API != api || (reason != "" && c.Reason != reason) || c.Time.After(at) {
				continue
			}
			if window > 0 && c.Time.Before(at.Add(-window)) {
				continue
			}
			n++
		}
		v := float64(n)
		return port.Result{Value: &v, Series: 1}, nil
	case "latest":
		reason := ""
		if len(parts) > 3 {
			reason = parts[3]
		}
		if len(parts) > 4 {
			return port.Result{}, fmt.Errorf("capture: query %q: too many parts", q.Expr)
		}
		for i := len(cs) - 1; i >= 0; i-- {
			c := cs[i]
			if c.API != api || (reason != "" && c.Reason != reason) || c.Time.After(at) {
				continue
			}
			age := at.Sub(c.Time).Seconds()
			text := c.File + " " + c.Reason
			if len(c.Violations) > 0 {
				text += " " + strings.Join(c.Violations, "; ")
			}
			return port.Result{Value: &age, Text: text, Series: 1}, nil
		}
		return port.Result{}, nil // no capture: no value (a rule using it does not match)
	}
	return port.Result{}, fmt.Errorf("capture: query %q: unknown kind %q (count | latest)", q.Expr, parts[1])
}

// ParseWindow: 30s, 30m, 24h, 7d.
func ParseWindow(s string) (time.Duration, error) {
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("window %q", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("window %q", s)
	}
	return d, nil
}
