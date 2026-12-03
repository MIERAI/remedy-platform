// Package bundle: a read-only port.Source over one incident bundle (INC-*.json) of an SRE incident
// dataset (not part of this repository; see testdata/ for the shape).
//
// Data rule (hard, enforced here and tested): only synthetic faultlab bundles may be loaded —
// file name and incident_id must start with "INC-1" and the cluster must not contain "gke".
// INC-0* bundles are company data: LoadDir never even opens them, Load refuses them by name
// before reading.
//
// What the source exposes is a sanitized view: the ground truth and every annotation field are
// removed, and the names that give the answer away in a fault lab (workload "cpu1-throttled",
// namespace "faultlab2", node names) are replaced by neutral ones. The ground truth is kept apart
// (Truth) for the evaluator; it is never reachable through Query or Overview.
//
// Query language (Expr of port.Query):
//
//	metric:<series>:<agg>   agg ∈ max | min | last | first | avg | delta (= last − first); null points skipped.
//	                        Value = the aggregate, Series = number of points used.
//	k8s:<path>              a path into the bundle's "kubernetes" object: dotted keys and [i] indexes,
//	                        e.g. pod_snapshot[0].restart_count, resources.containers.app.limits.memory.
//	                        Aliases: last_exit_code, last_reason, restart_count, phase, waiting_reason
//	                        (pod_snapshot[0], last_terminated falling back to current_terminated),
//	                        limits.cpu | limits.memory | requests.cpu | requests.memory (first container).
//	                        Numbers → Value; strings → Text (k8s quantities like 512Mi / 40m also get
//	                        Value in bytes / cores); objects and lists → compact JSON in Text (≤ 300 chars).
//	logs:grep:<regex>       RE2 regex over every log line of the bundle (both instances, de-duplicated,
//	                        rendered "SEVERITY message"). Value = matching line count, Text = first match
//	                        (≤ 200 chars). Prefix (?i) for case-insensitive.
//	events:grep:<regex>     same over Kubernetes events rendered "Type Reason: message".
//
// Unknown series, paths, aggregations or query kinds are errors.
package bundle

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Neutral names that replace the giveaway names of a fault-lab bundle.
const (
	AnonWorkload  = "svc-a"
	AnonNamespace = "shop"
	AnonNode      = "node-1"
)

var registryOrgRe = regexp.MustCompile(`((?:ghcr\.io|docker\.io|quay\.io|gcr\.io|[a-z0-9-]+\.pkg\.dev|registry\.[a-z0-9.-]+)/)[A-Za-z0-9._-]+/`)

// ErrForbidden: the bundle is not allowed to be loaded (data rule).
var ErrForbidden = errors.New("bundle: forbidden by data rule (only synthetic INC-1* bundles outside GKE)")

// Allowed reports whether an incident may be used: id must start with "INC-1" and the cluster must
// not contain "gke" (case-insensitive). Every path that feeds a model goes through this check.
func Allowed(id, cluster string) error {
	if !strings.HasPrefix(id, "INC-1") {
		return fmt.Errorf("%w: id %q", ErrForbidden, id)
	}
	if strings.Contains(strings.ToLower(cluster), "gke") {
		return fmt.Errorf("%w: cluster %q", ErrForbidden, cluster)
	}
	return nil
}

// Truth: the dataset's ground truth (for evaluation only).
type Truth struct {
	Category    string `json:"root_cause_category"`
	RootCause   string `json:"root_cause"`
	Remediation string `json:"remediation"`
	Confidence  string `json:"confidence"`
}

// Bundle: one loaded, sanitized incident.
type Bundle struct {
	ID       string
	Path     string
	Scored   bool   // false when the dataset marks it scored:false (ambiguous set)
	Workload string // original workload name (not exposed to models)
	truth    Truth
	view     map[string]any // sanitized bundle, what queries see
}

// Truth returns the ground truth. Never pass it to a model.
func (b *Bundle) Truth() Truth { return b.truth }

// Load reads one bundle file, enforcing the data rule before and after reading.
func Load(path string) (*Bundle, error) {
	base := filepath.Base(path)
	if err := Allowed(strings.TrimSuffix(base, ".json"), ""); err != nil {
		return nil, err // refuse before opening the file
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var meta struct {
		ID          string          `json:"incident_id"`
		Cluster     string          `json:"cluster"`
		Namespace   string          `json:"namespace"`
		Workload    string          `json:"workload"`
		Scored      *bool           `json:"scored"`
		GroundTruth json.RawMessage `json:"ground_truth"`
		Kubernetes  struct {
			PodSnapshot []struct {
				Node    string `json:"node"`
				Cluster string `json:"cluster"`
			} `json:"pod_snapshot"`
		} `json:"kubernetes"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("bundle %s: %w", base, err)
	}
	if err := Allowed(meta.ID, meta.Cluster); err != nil {
		return nil, err
	}
	for _, p := range meta.Kubernetes.PodSnapshot {
		if err := Allowed(meta.ID, p.Cluster); err != nil {
			return nil, err
		}
	}
	b := &Bundle{ID: meta.ID, Path: path, Scored: meta.Scored == nil || *meta.Scored, Workload: meta.Workload}
	if len(meta.GroundTruth) > 0 {
		_ = json.Unmarshal(meta.GroundTruth, &b.truth)
	}

	// Anonymize giveaway names in the raw text (longest first so "faultlab2" goes before "faultlab").
	repl := map[string]string{}
	if len(meta.Workload) >= 4 {
		repl[meta.Workload] = AnonWorkload
	}
	if len(meta.Namespace) >= 4 {
		repl[meta.Namespace] = AnonNamespace
	}
	for _, p := range meta.Kubernetes.PodSnapshot {
		if len(p.Node) >= 4 {
			repl[p.Node] = AnonNode
		}
	}
	if len(meta.Cluster) >= 4 {
		repl[meta.Cluster] = "cluster-1"
	}
	keys := make([]string, 0, len(repl))
	for k := range repl {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	for _, k := range keys {
		raw = bytes.ReplaceAll(raw, []byte(k), []byte(repl[k]))
	}
	// Registry organisations in image references can name the owner (a company); keep the registry
	// and the image name, replace the organisation.
	raw = registryOrgRe.ReplaceAll(raw, []byte("${1}org-1/"))
	var view map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&view); err != nil {
		return nil, fmt.Errorf("bundle %s: %w", base, err)
	}
	stripAnnotations(view)
	b.view = view
	return b, nil
}

// stripAnnotations removes the answer and every dataset-annotation field from the view.
func stripAnnotations(v any) {
	switch t := v.(type) {
	case map[string]any:
		for k := range t {
			switch {
			case strings.HasPrefix(k, "_"),
				k == "ground_truth", k == "scored", k == "excluded_reason", k == "annotated_by",
				k == "revision_note", k == "reviewer_notes", k == "cluster":
				delete(t, k)
			default:
				stripAnnotations(t[k])
			}
		}
	case []any:
		for _, e := range t {
			stripAnnotations(e)
		}
	}
}

// LoadDir loads every allowed bundle in dir. It only globs INC-1*.json, so company bundles
// (INC-0*) are never opened.
func LoadDir(dir string) ([]*Bundle, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "INC-1*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	var out []*Bundle
	for _, p := range paths {
		b, err := Load(p)
		if err != nil {
			if errors.Is(err, ErrForbidden) {
				continue
			}
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}
