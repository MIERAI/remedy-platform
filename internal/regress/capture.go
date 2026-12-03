package regress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/gitops"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Checkouter: a fresh working copy of a repo's default branch (port.Forge has it).
type Checkouter interface {
	Checkout(ctx context.Context, repo string) (string, error)
}

// Capturer: the platform side (server hook). Begin runs when an incident is diagnosed — the symptom as the
// diagnoser saw it (after the context providers), the moment, the target application's gitops tree as it was then
// (before any fix of this incident is merged) — into <Dir>/.open/<incident>.json; Finish runs when the incident
// closes and writes the fixture <Dir>/<incident>.json with the diagnosis's query results and the label
// (verified-resolved, a human label already on it, or pending-label).
type Capturer struct {
	Dir       string
	DataClass string // synthetic | personal (config regression.data_class)
	Instance  string
	Forge     Checkouter // optional: no gitops tree without it
	Now       func() time.Time
}

const (
	maxFile = 256 << 10
	maxTree = 2 << 20
)

func (c *Capturer) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *Capturer) openPath(id string) string { return filepath.Join(c.Dir, ".open", id+".json") }

// Begin snapshots a symptom at diagnosis time (once per incident: a re-diagnosis keeps the first snapshot).
func (c *Capturer) Begin(ctx context.Context, incident string, s contract.Symptom, at time.Time) error {
	p := c.openPath(incident)
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	f := Fixture{Schema: Schema, ID: incident, Made: c.now(), DataClass: c.DataClass, Instance: c.Instance,
		Incidents: []Incident{{ID: incident, Symptom: s, EvalAt: at.UTC()}}}
	f.Incidents[0].Symptom.Target.Repo = ""
	if c.Forge != nil && s.Target.Kind == "k8s-workload" && s.Target.Repo != "" && s.Target.Namespace != "" {
		tree, err := c.tree(ctx, s.Target.Repo, s.Target.Namespace)
		if err != nil {
			f.Origin = "gitops 树没有取到: " + err.Error()
		}
		f.Gitops = tree
	}
	Redact(&f)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o644)
}

// tree: the files of the namespace's application directory at the repo's default branch (text files only,
// bounded).
func (c *Capturer) tree(ctx context.Context, repo, namespace string) (map[string]string, error) {
	dir, err := c.Forge.Checkout(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	app, err := gitops.AppDir(dir, namespace)
	if err != nil || app == "" {
		return nil, fmt.Errorf("no application for namespace %s: %v", namespace, err)
	}
	out, total := map[string]string{}, 0
	err = filepath.WalkDir(filepath.Join(dir, filepath.FromSlash(app)), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > maxFile {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if bytes.IndexByte(b, 0) >= 0 {
			return nil // binary
		}
		if total += len(b); total > maxTree {
			return errors.New("application tree larger than 2 MiB")
		}
		rel, _ := filepath.Rel(dir, p)
		out[path.Clean(filepath.ToSlash(rel))] = string(b)
		return nil
	})
	return out, err
}

// Finish writes the fixture of a closed incident. The open snapshot is used when there is one; a human label
// already on an existing fixture is kept.
func (c *Capturer) Finish(ctx context.Context, inc port.Incident) (string, error) {
	now := c.now()
	var f Fixture
	if b, err := os.ReadFile(c.openPath(inc.ID)); err == nil {
		if err := json.Unmarshal(b, &f); err != nil {
			return "", err
		}
	} else {
		sy := inc.Symptom
		sy.Target.Repo = ""
		at := inc.CreatedAt
		if inc.Diagnosis != nil && !inc.Diagnosis.At.IsZero() {
			at = inc.Diagnosis.At
		}
		f = Fixture{Schema: Schema, ID: inc.ID, Incidents: []Incident{{ID: inc.ID, Symptom: sy, EvalAt: at.UTC()}}}
	}
	f.Schema, f.ID, f.DataClass, f.Instance, f.Made = Schema, inc.ID, c.DataClass, c.Instance, now
	if f.Gitops == nil {
		f.Gitops = map[string]string{}
	}
	in := &f.Incidents[0]
	if inc.Diagnosis != nil && !inc.Diagnosis.At.IsZero() {
		in.EvalAt = inc.Diagnosis.At.UTC()
	}
	in.Recorded = RecordedOf(inc.Diagnosis)
	in.Live = LiveOf(inc)
	f.Origin = fmt.Sprintf("实例 %s 的事件 %s 结束(%s)时自动收集", orDash(c.Instance), inc.ID, inc.State)
	prev, err := Read(filepath.Join(c.Dir, inc.ID+".json"))
	switch {
	case err == nil && prev.Label != nil && prev.Label.Status == StatusLabeled && prev.Label.Source == SourceHuman:
		f.Expect, f.Label = prev.Expect, prev.Label
	default:
		if e, l, why := Verified(inc, now); e != nil {
			f.Expect, f.Label = e, l
		} else {
			f.Expect, f.Label = nil, Pending(why, now)
		}
	}
	p, err := Write(c.Dir, f)
	if err != nil {
		return "", err
	}
	_ = os.Remove(c.openPath(inc.ID))
	return p, nil
}

// SetLabel: a person's label on a fixture (remedy regress label). The expectation is theirs entirely.
func SetLabel(path string, e Expect, by, note string, now time.Time) (Fixture, error) {
	f, err := Read(path)
	if err != nil {
		return f, err
	}
	if !f.Regression() {
		return f, fmt.Errorf("%s is not a regression fixture", path)
	}
	if e.Category == "" {
		return f, fmt.Errorf("the category is required")
	}
	if e.Workload == "" && len(f.Incidents) > 0 {
		e.Workload = f.Incidents[0].Symptom.Target.Name
	}
	f.Expect = &e
	f.Label = &Label{Status: StatusLabeled, Source: SourceHuman, By: by, At: now.UTC(), Note: note}
	_, err = Write(filepath.Dir(path), f)
	return f, err
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
