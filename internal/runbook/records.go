// Package runbook: when the same kind of incident happened at least twice (same category, same workload
// signature), draft a runbook from the incidents — symptoms, evidence queries, diagnosis steps, fix,
// verification, links — deterministically from the records; a model may only add a short summary (design §6.12).
package runbook

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/obsgap"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Record: one incident as the platform recorded it.
type Record struct {
	Incident port.Incident
	Report   string      // the Markdown report ("" when the record came from the store)
	Gap      *obsgap.Gap // the SLI gap check, when there was one
	Legacy   bool        // read from an old report (no .incident.json): symptom parsed from the Markdown header
}

// LoadReports reads the report directories (report-only reports: <date>/<incident>.md, with .incident.json /
// .ai.json / .obsgap.json next to them). The same incident in several directories: the latest diagnosis wins
// (e.g. a re-diagnosis in a sandbox).
func LoadReports(dirs ...string) ([]Record, error) {
	byID := map[string]Record{}
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := d.Name()
			if d.IsDir() || !strings.HasPrefix(name, "inc-") || !strings.HasSuffix(name, ".md") || strings.HasSuffix(name, ".obsgap.md") {
				return nil
			}
			r, err := loadOne(p)
			if err != nil {
				return err
			}
			if r == nil {
				return nil
			}
			if old, ok := byID[r.Incident.ID]; ok && diagAt(old).After(diagAt(*r)) {
				return nil
			}
			byID[r.Incident.ID] = *r
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	out := make([]Record, 0, len(byID))
	for _, r := range byID {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Incident.ID < out[j].Incident.ID })
	return out, nil
}

func diagAt(r Record) time.Time {
	if d := r.Incident.Diagnosis; d != nil {
		return d.At
	}
	return time.Time{}
}

func loadOne(md string) (*Record, error) {
	base := strings.TrimSuffix(md, ".md")
	r := &Record{Report: md}
	if b, err := os.ReadFile(base + ".incident.json"); err == nil {
		if err := json.Unmarshal(b, &r.Incident); err != nil {
			return nil, errors.New(base + ".incident.json: " + err.Error())
		}
	} else {
		b, err := os.ReadFile(md)
		if err != nil {
			return nil, err
		}
		inc, ok := parseLegacy(filepath.Base(base), string(b))
		if !ok {
			return nil, nil // not a diagnosis report
		}
		r.Incident, r.Legacy = inc, true
		if b, err := os.ReadFile(base + ".ai.json"); err == nil {
			var run struct {
				Diagnosis *contract.Diagnosis `json:"diagnosis"`
			}
			if json.Unmarshal(b, &run) == nil && run.Diagnosis != nil {
				r.Incident.Diagnosis = run.Diagnosis
			}
		}
	}
	if b, err := os.ReadFile(base + ".obsgap.json"); err == nil {
		var g obsgap.Gap
		if json.Unmarshal(b, &g) == nil {
			r.Gap = &g
		}
	}
	return r, nil
}

// parseLegacy: the symptom (and the conclusion's category) from a report's header lines — reports written
// before .incident.json existed (server.RenderReport).
func parseLegacy(id, md string) (port.Incident, bool) {
	inc := port.Incident{ID: id, State: "report-only"}
	s := &inc.Symptom
	s.Schema = contract.SchemaSymptom
	field := func(l, k string) (string, bool) {
		p := "- " + k + "："
		if !strings.HasPrefix(l, p) {
			return "", false
		}
		return strings.TrimPrefix(l, p), true
	}
	unq := func(v string) string { return strings.Trim(v, "`") }
	found := false
	var cat, layer string
	for _, l := range strings.Split(md, "\n") {
		if v, ok := field(l, "类型"); ok {
			s.Kind, found = unq(v), true
		} else if v, ok := field(l, "对象"); ok {
			parts := strings.Split(v, " / ")
			if len(parts) >= 1 {
				s.Target.Kind = parts[0]
			}
			if len(parts) >= 3 {
				s.Target.Namespace, s.Target.Name = parts[1], parts[2]
			} else if len(parts) == 2 {
				s.Target.Name = parts[1]
			}
		} else if v, ok := field(l, "概要"); ok {
			s.Summary = v
		} else if v, ok := field(l, "开始"); ok {
			if i := strings.Index(v, "（"); i > 0 {
				v = v[:i]
			}
			s.StartsAt, _ = time.Parse(time.RFC3339, strings.TrimSpace(v))
			inc.CreatedAt = s.StartsAt
		} else if v, ok := field(l, "来源"); ok {
			src, rest, _ := strings.Cut(v, "；")
			s.Source = src
			if i := strings.Index(rest, "症状 "); i >= 0 {
				s.ID = strings.TrimSuffix(strings.Fields(rest[i+len("症状 "):])[0], "，")
			}
			if i := strings.Index(rest, "指纹 `"); i >= 0 {
				s.Fingerprint = strings.SplitN(rest[i+len("指纹 `"):], "`", 2)[0]
			}
		} else if v, ok := field(l, "告警标签"); ok {
			s.Labels = map[string]string{}
			for _, kv := range strings.Split(unq(v), ", ") {
				if k, val, ok := strings.Cut(kv, "="); ok {
					s.Labels[k] = val
				}
			}
		} else if v, ok := field(l, "类别"); ok && cat == "" {
			c, rest, _ := strings.Cut(v, "，")
			cat = unq(c)
			if i := strings.Index(rest, "修复层："); i >= 0 {
				layer = strings.Fields(rest[i+len("修复层："):])[0]
			}
		}
	}
	if !found {
		return inc, false
	}
	if cat != "" {
		inc.Diagnosis = &contract.Diagnosis{Conclusion: &contract.Conclusion{Category: cat, Layer: contract.Layer(layer)}}
	}
	return inc, true
}

// LoadStore: every incident of a state store (any state).
func LoadStore(ctx context.Context, st port.Store) ([]Record, error) {
	incs, err := st.ListByState(ctx, "open", "diagnosing", "diagnosed", "proposed", "pr-open", "merged", "verifying",
		"resolved", "not-effective", "rejected", "report-only", "no-fix")
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(incs))
	for _, i := range incs {
		out = append(out, Record{Incident: i})
	}
	return out, nil
}
