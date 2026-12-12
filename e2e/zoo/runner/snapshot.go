package main

// Frozen evidence (zoo-snapshot/v2; design research/2026-12-12-replay/DESIGN.md v0.2). Just before the platform's first
// diagnosis of a live scenario (ZOO_SNAPSHOT=on, after the first SLO alert) the runner freezes what the AI's evidence
// sources would answer: the Kubernetes objects (every kind the `kube` source can be asked for, cluster-wide, never
// Secrets), the container logs and the database's fixed query results. A replay answers the sources from this snapshot
// instead of the cluster (a `kubectl` and a `psql` that read it, snapshot_fake.go), so the AI's own queries work in a
// replay as they did live and a replay costs model calls only.
//
// What makes it evidence and not a pile of JSON (the review of 2026-12-12):
//   - every item has its own collection time and a STATUS: ok, empty (succeeded, nothing there), absent-kind (the cluster
//     has no such resource type), error, timeout, denied, not-run. "Not collected" is never "does not exist"; the original
//     error text is kept so a replay reproduces the same answer;
//   - three times are kept apart: when collection started (the snapshot's reference time), when each item was read, and
//     the first alert / diagnosis-not-before times; `validity` says only that the items fell inside the window and the
//     collection was complete, not that the systems were read atomically;
//   - the manifest carries a content hash per item and a snapshot_id over all of it (content-addressed: a changed file or
//     manifest is a different snapshot; verifySnapshot refuses a snapshot whose content does not match);
//   - the visibility (which sources were on and with which flags, the condition restricted/parity, the rendered config's
//     hash) is recorded, so a replay can never give the model a source or a permission the live run did not have.
//
//	<scenario>/snapshot/manifest.json
//	<scenario>/snapshot/kube/<kind>.json              `kubectl get <kind> -A -o json`
//	<scenario>/snapshot/logs/<ns>/<pod>/<container>[.prev].log
//	<scenario>/snapshot/pg/<query>.out                the fixed queries of source/pgobserve, as psql printed them

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/source/pgobserve"
)

const (
	snapshotSchema      = "zoo-snapshot/v2"
	snapshotToolVersion = "snapshot-2"
	logTail             = 200
	// Candidate window of a snapshot's collection (design 13.1: to be set from the measured spans, not final).
	candidateSpan = 15 * time.Second
)

// Item statuses (design 13.4). "unsupported" and ReplayError exist only on the replay side.
const (
	stOK         = "ok"
	stEmpty      = "empty"
	stAbsentKind = "absent-kind"
	stError      = "error"
	stTimeout    = "timeout"
	stDenied     = "denied"
	stNotRun     = "not-run"
)

func snapshotOn() bool { return strings.TrimSpace(os.Getenv("ZOO_SNAPSHOT")) == "on" }

// SnapItem: one piece of evidence and how it was collected.
type SnapItem struct {
	ID            string    `json:"id"` // kube/<kind> | logs/<ns>/<pod>/<container>[.prev] | pg/<query>
	Source        string    `json:"source"`
	Command       string    `json:"command,omitempty"`
	Scope         string    `json:"scope,omitempty"`
	File          string    `json:"file,omitempty"`
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at"`
	Status        string    `json:"status"`
	Bytes         int       `json:"bytes,omitempty"`
	SHA256        string    `json:"sha256,omitempty"`
	OriginalError string    `json:"original_error,omitempty"` // what the live collection said (a replay says the same)
	Warnings      string    `json:"warnings,omitempty"`       // text kubectl printed before the JSON (e.g. a deprecation warning); not part of the frozen answer
	// logs
	PodUID      string `json:"pod_uid,omitempty"`
	ContainerID string `json:"container_id,omitempty"`
	Restarts    int    `json:"restarts,omitempty"`
	Previous    bool   `json:"previous,omitempty"`
	Lines       int    `json:"lines,omitempty"`
	Truncated   bool   `json:"truncated,omitempty"` // the tail cut it: more lines existed
	// pg
	QuerySHA256 string `json:"query_sha256,omitempty"` // the fixed query's definition, so an old result is tied to its SQL
}

// SnapValidity: what is claimed about the collection (never "atomic").
type SnapValidity struct {
	Complete       bool               `json:"complete"` // every kind answered (ok / empty / absent-kind) and the pods and database were read
	SpanSeconds    float64            `json:"span_s"`   // collection start to end
	PerSourceSpan  map[string]float64 `json:"per_source_span_s,omitempty"`
	InsideWindow   bool               `json:"inside_candidate_window"` // span <= the candidate window (not a final threshold)
	Failures       []string           `json:"failures,omitempty"`
	ScenarioStatus string             `json:"scenario_validity"` // "unknown" here: the question's validity comes from its validation
}

// SnapManifest: manifest.json.
type SnapManifest struct {
	Schema               string         `json:"schema"`
	SnapshotID           string         `json:"snapshot_id"`
	Scenario             string         `json:"scenario"`
	LaneNamespace        string         `json:"lane_namespace"`
	ToolVersion          string         `json:"tool_version"`
	InjectedAt           time.Time      `json:"injected_at,omitempty"`
	FirstAlertAt         time.Time      `json:"first_alert_at,omitempty"`
	ReferenceTime        time.Time      `json:"snapshot_reference_time"` // = collection start
	CollectionStartedAt  time.Time      `json:"collection_started_at"`
	CollectionFinishedAt time.Time      `json:"collection_finished_at"`
	DiagnosisNotBefore   time.Time      `json:"diagnosis_not_before"` // the diagnosis starts right after the collection ends
	Condition            string         `json:"condition"`            // restricted | parity
	ConfigSHA256         string         `json:"rendered_config_sha256,omitempty"`
	Visibility           map[string]any `json:"visibility"` // the sources that were on, with their flags (no paths)
	Redaction            string         `json:"redaction"`
	Validity             SnapValidity   `json:"validity"`
	Items                []SnapItem     `json:"items"`
}

// snapKinds: what is frozen. Namespaced and cluster-scoped kinds, all read with -A. No Secrets.
var snapKinds = []string{"pods", "deployments", "replicasets", "statefulsets", "daemonsets", "services", "endpoints", "networkpolicies",
	"events", "jobs", "cronjobs", "configmaps", "resourcequotas", "horizontalpodautoscalers", "poddisruptionbudgets", "ingresses",
	"persistentvolumeclaims", "nodes", "namespaces", "persistentvolumes", "storageclasses", "serviceaccounts",
	"validatingwebhookconfigurations.admissionregistration.k8s.io", "mutatingwebhookconfigurations.admissionregistration.k8s.io",
	"validatingadmissionpolicies.admissionregistration.k8s.io", "validatingadmissionpolicybindings.admissionregistration.k8s.io",
	"podchaos.chaos-mesh.org", "networkchaos.chaos-mesh.org", "stresschaos.chaos-mesh.org", "iochaos.chaos-mesh.org", "timechaos.chaos-mesh.org"}

// snapInput: what a collection needs; Kubectl is r.kubectl in a live run and a fake in tests.
type snapInput struct {
	Scenario, Namespace string
	Kubectl             func(ctx context.Context, args ...string) (string, error)
	Now                 func() time.Time
	Condition           string
	ConfigPath          string // the rendered live config (visibility and its hash are taken from it)
	InjectedAt          time.Time
	FirstAlertAt        time.Time
}

func sha(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// classify: the status of a kubectl call.
func classifyKubectl(out string, err error) (status, msg string) {
	if err == nil {
		return stOK, ""
	}
	m := err.Error()
	low := strings.ToLower(m + " " + out)
	switch {
	case strings.Contains(low, "doesn't have a resource type"), strings.Contains(low, "the server could not find the requested resource"),
		strings.Contains(low, "no matches for kind"):
		return stAbsentKind, truncate(m, 400)
	case strings.Contains(low, "forbidden"):
		return stDenied, truncate(m, 400)
	case strings.Contains(low, "timed out"), strings.Contains(low, "deadline exceeded"), strings.Contains(low, "signal: killed"):
		return stTimeout, truncate(m, 400)
	}
	return stError, truncate(m, 400)
}

// splitJSON: kubectl prints warnings on stderr and the runner's helper returns both; the answer starts at the first line
// that begins with "{".
func splitJSON(out string) (body, warn string) {
	if strings.HasPrefix(out, "{") {
		return out, ""
	}
	if i := strings.Index(out, "\n{"); i >= 0 {
		return out[i+1:], strings.TrimSpace(out[:i])
	}
	return out, ""
}

func listCount(out string) int {
	var l struct {
		Items []json.RawMessage `json:"items"`
	}
	if json.Unmarshal([]byte(out), &l) != nil {
		return -1
	}
	return len(l.Items)
}

// takeSnapshotTo freezes the evidence into root (<scenario>/snapshot). It never fails the scenario: an item that cannot be
// collected gets its status and error text. Returns the manifest.
func takeSnapshotTo(ctx context.Context, root string, in snapInput) (*SnapManifest, error) {
	if in.Now == nil {
		in.Now = time.Now
	}
	for _, d := range []string{"kube", "logs", "pg"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			return nil, err
		}
	}
	m := &SnapManifest{Schema: snapshotSchema, Scenario: in.Scenario, LaneNamespace: in.Namespace, ToolVersion: snapshotToolVersion,
		InjectedAt: in.InjectedAt.UTC(), FirstAlertAt: in.FirstAlertAt.UTC(), Condition: in.Condition,
		Redaction: "none at collection: the snapshot holds raw synthetic-data text; every source redacts at read time (kubelogs.Redact, kubeobj, pgobserve), a replay reads through the same sources"}
	if m.Condition == "" {
		m.Condition = "parity"
	}
	m.Visibility, m.ConfigSHA256 = visibilityOf(in.ConfigPath)
	start := in.Now().UTC()
	m.ReferenceTime, m.CollectionStartedAt = start, start

	var mu sync.Mutex
	add := func(it SnapItem) { mu.Lock(); m.Items = append(m.Items, it); mu.Unlock() }
	write := func(rel string, b []byte) (string, bool) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", false
		}
		return sha(b), os.WriteFile(p, b, 0o644) == nil
	}
	run := func(f func()) {}
	_ = run

	// 1. Kubernetes objects, a few at a time
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	var podsJSON string
	for _, k := range snapKinds {
		wg.Add(1)
		sem <- struct{}{}
		go func(k string) {
			defer wg.Done()
			defer func() { <-sem }()
			it := SnapItem{ID: "kube/" + k, Source: "kube", Command: "kubectl get " + k + " -A -o json", Scope: "cluster", StartedAt: in.Now().UTC()}
			out, err := in.Kubectl(ctx, "get", k, "-A", "-o", "json")
			it.FinishedAt = in.Now().UTC()
			st, msg := classifyKubectl(out, err)
			it.Status, it.OriginalError = st, msg
			if st == stOK {
				out, it.Warnings = splitJSON(out)
				n := listCount(out)
				switch {
				case n < 0:
					it.Status, it.OriginalError = stError, "the answer is not a list"
				case n == 0:
					it.Status = stEmpty
				}
				if it.Status == stOK || it.Status == stEmpty {
					rel := "kube/" + k + ".json"
					if h, ok := write(rel, []byte(out)); ok {
						it.File, it.SHA256, it.Bytes = rel, h, len(out)
					} else {
						it.Status, it.OriginalError = stError, "could not write the snapshot file"
					}
				}
			}
			if k == "pods" && (it.Status == stOK || it.Status == stEmpty) {
				mu.Lock()
				podsJSON = out
				mu.Unlock()
			}
			add(it)
		}(k)
	}
	wg.Wait()

	// 2. logs of every container of every pod of the lane (current and previous), identified by pod UID and container id
	type ctr struct {
		pod, uid, name, id string
		restarts           int
	}
	var ctrs []ctr
	if podsJSON != "" {
		var pl struct {
			Items []struct {
				Metadata struct{ Name, Namespace, UID string }        `json:"metadata"`
				Spec     struct{ Containers []struct{ Name string } } `json:"spec"`
				Status   struct {
					ContainerStatuses []struct {
						Name, ContainerID string
						RestartCount      int
					} `json:"containerStatuses"`
				} `json:"status"`
			} `json:"items"`
		}
		_ = json.Unmarshal([]byte(podsJSON), &pl)
		for _, p := range pl.Items {
			if p.Metadata.Namespace != in.Namespace {
				continue
			}
			for _, c := range p.Spec.Containers {
				x := ctr{pod: p.Metadata.Name, uid: p.Metadata.UID, name: c.Name}
				for _, cs := range p.Status.ContainerStatuses {
					if cs.Name == c.Name {
						x.id, x.restarts = cs.ContainerID, cs.RestartCount
					}
				}
				ctrs = append(ctrs, x)
			}
		}
	}
	for _, c := range ctrs {
		for _, prev := range []bool{false, true} {
			wg.Add(1)
			sem <- struct{}{}
			go func(c ctr, prev bool) {
				defer wg.Done()
				defer func() { <-sem }()
				id := "logs/" + in.Namespace + "/" + c.pod + "/" + c.name
				args := []string{"logs", "-n", in.Namespace, c.pod, "-c", c.name, fmt.Sprintf("--tail=%d", logTail)}
				if prev {
					id, args = id+".prev", append(args, "--previous")
				}
				it := SnapItem{ID: id, Source: "logs", Command: "kubectl " + strings.Join(args, " "), Scope: in.Namespace + "/" + c.pod,
					PodUID: c.uid, ContainerID: c.id, Restarts: c.restarts, Previous: prev, StartedAt: in.Now().UTC()}
				out, err := in.Kubectl(ctx, args...)
				it.FinishedAt = in.Now().UTC()
				st, msg := classifyKubectl(out, err)
				it.Status, it.OriginalError = st, msg
				if st == stOK {
					if strings.TrimSpace(out) == "" {
						it.Status = stEmpty
					}
					it.Lines = strings.Count(out, "\n")
					it.Truncated = it.Lines >= logTail
					rel := id + ".log"
					if h, ok := write(rel, []byte(out)); ok {
						it.File, it.SHA256, it.Bytes = rel, h, len(out)
					} else {
						it.Status, it.OriginalError = stError, "could not write the snapshot file"
					}
				}
				add(it)
			}(c, prev)
		}
	}
	wg.Wait()

	// 3. the database's fixed queries, tied to their definition
	names := make([]string, 0, len(pgobserve.Queries))
	for n := range pgobserve.Queries {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		q := pgobserve.Queries[n]
		it := SnapItem{ID: "pg/" + n, Source: "pg", Command: "psql -c <" + n + ">", Scope: in.Namespace + "/deploy/postgres", QuerySHA256: sha([]byte(q)), StartedAt: in.Now().UTC()}
		out, err := in.Kubectl(ctx, "-n", in.Namespace, "exec", "deploy/postgres", "--", "env", "PGOPTIONS="+pgobserve.SessionOptions,
			"psql", "-U", "app", "-d", "app", "-X", "-A", "-t", "-F", "|", "-c", q)
		it.FinishedAt = in.Now().UTC()
		st, msg := classifyKubectl(out, err)
		it.Status, it.OriginalError = st, msg
		if st == stOK {
			if strings.TrimSpace(out) == "" {
				it.Status = stEmpty
			}
			rel := "pg/" + n + ".out"
			if h, ok := write(rel, []byte(out)); ok {
				it.File, it.SHA256, it.Bytes = rel, h, len(out)
			} else {
				it.Status, it.OriginalError = stError, "could not write the snapshot file"
			}
		}
		add(it)
	}

	m.CollectionFinishedAt = in.Now().UTC()
	m.DiagnosisNotBefore = m.CollectionFinishedAt
	sort.Slice(m.Items, func(i, j int) bool { return m.Items[i].ID < m.Items[j].ID })
	m.Validity = validityOf(m)
	m.SnapshotID = snapshotID(m)
	b, _ := json.MarshalIndent(m, "", " ")
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), b, 0o644); err != nil {
		return m, err
	}
	sealSnapshot(root, m)
	return m, nil
}

func validityOf(m *SnapManifest) SnapValidity {
	v := SnapValidity{ScenarioStatus: "unknown", PerSourceSpan: map[string]float64{}}
	v.SpanSeconds = m.CollectionFinishedAt.Sub(m.CollectionStartedAt).Seconds()
	v.InsideWindow = m.CollectionFinishedAt.Sub(m.CollectionStartedAt) <= candidateSpan
	first, last := map[string]time.Time{}, map[string]time.Time{}
	podsRead, pgRead := false, false
	for _, it := range m.Items {
		if t, ok := first[it.Source]; !ok || it.StartedAt.Before(t) {
			first[it.Source] = it.StartedAt
		}
		if t := last[it.Source]; it.FinishedAt.After(t) {
			last[it.Source] = it.FinishedAt
		}
		switch {
		case it.ID == "kube/pods" && (it.Status == stOK || it.Status == stEmpty):
			podsRead = true
		case it.Source == "pg" && (it.Status == stOK || it.Status == stEmpty):
			pgRead = true
		}
		if it.Source == "kube" && it.Status != stOK && it.Status != stEmpty && it.Status != stAbsentKind {
			v.Failures = append(v.Failures, it.ID+": "+it.Status)
		}
	}
	for s, t := range first {
		v.PerSourceSpan[s] = last[s].Sub(t).Seconds()
	}
	if !podsRead {
		v.Failures = append(v.Failures, "pods were not read")
	}
	if !pgRead {
		v.Failures = append(v.Failures, "the database fixed queries were not read")
	}
	if !v.InsideWindow {
		v.Failures = append(v.Failures, fmt.Sprintf("collection took %.1fs (candidate window %s)", v.SpanSeconds, candidateSpan))
	}
	v.Complete = podsRead && pgRead && len(v.Failures) == 0
	sort.Strings(v.Failures)
	return v
}

// snapshotID: sha256 over the manifest (its own id left empty), so any content hash, status or time that differs is a
// different snapshot. The manifest is marshalled by struct, so the bytes are deterministic.
func snapshotID(m *SnapManifest) string {
	c := *m
	c.SnapshotID = ""
	b, _ := json.Marshal(c)
	return "snap-" + sha(b)[:24]
}

// sealSnapshot: files read-only. This is a convenience only: the guarantee is the hash check (verifySnapshot).
func sealSnapshot(root string, m *SnapManifest) {
	_ = os.Chmod(filepath.Join(root, "manifest.json"), 0o444)
	for _, it := range m.Items {
		if it.File != "" {
			_ = os.Chmod(filepath.Join(root, filepath.FromSlash(it.File)), 0o444)
		}
	}
}

func loadManifest(root string) (*SnapManifest, error) {
	b, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m SnapManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("manifest.json: %w", err)
	}
	if m.Schema != snapshotSchema {
		return nil, fmt.Errorf("manifest.json: schema %q (want %s)", m.Schema, snapshotSchema)
	}
	return &m, nil
}

// verifySnapshot: the manifest's id and every file's content hash must match. A replay refuses a snapshot that does not.
func verifySnapshot(root string) (*SnapManifest, error) {
	m, err := loadManifest(root)
	if err != nil {
		return nil, err
	}
	if want := snapshotID(m); m.SnapshotID != want {
		return nil, fmt.Errorf("snapshot id %s does not match the manifest content (%s): the manifest was changed", m.SnapshotID, want)
	}
	for _, it := range m.Items {
		if it.File == "" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(it.File)))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", it.ID, err)
		}
		if got := sha(b); got != it.SHA256 {
			return nil, fmt.Errorf("%s: content hash %s does not match the manifest (%s): the file was changed", it.ID, got[:12], it.SHA256[:12])
		}
	}
	return m, nil
}

// visibilityOf: which evidence sources the live run had, with their flags but without paths or credentials, and the hash
// of the whole rendered config. A replay applies exactly this visibility.
func visibilityOf(cfgPath string) (map[string]any, string) {
	vis := map[string]any{}
	if cfgPath == "" {
		return vis, ""
	}
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		return vis, ""
	}
	var m map[string]any
	if yaml.Unmarshal(b, &m) != nil {
		return vis, sha(b)
	}
	drop := map[string]bool{"kubeconfig": true, "context": true, "kubectl": true, "command": true, "timeout": true}
	for _, sec := range []string{"logs", "kube_objects", "db_observe", "external_actors"} {
		if sm, ok := m[sec].(map[string]any); ok {
			c := map[string]any{}
			for k, v := range sm {
				if !drop[k] {
					c[k] = v
				}
			}
			vis[sec] = c
		}
	}
	if ai, ok := m["ai"].(map[string]any); ok {
		c := map[string]any{}
		for _, k := range []string{"samples", "max_turns", "max_queries", "challenge"} {
			if v, ok := ai[k]; ok {
				c[k] = v
			}
		}
		vis["ai"] = c
	}
	return vis, sha(b)
}

// takeSnapshot: the live run's snapshot, into <scenario>/snapshot, just before the first diagnosis.
func (r *runner) takeSnapshot(ctx context.Context, dir, cfgPath string, injected, firstAlert time.Time) {
	cond := strings.TrimSpace(os.Getenv("ZOO_OBSERVE_LEVEL"))
	_, _ = takeSnapshotTo(ctx, filepath.Join(dir, "snapshot"), snapInput{Scenario: filepath.Base(dir), Namespace: r.ns, Kubectl: r.kubectl,
		Condition: cond, ConfigPath: cfgPath, InjectedAt: injected, FirstAlertAt: firstAlert})
}
