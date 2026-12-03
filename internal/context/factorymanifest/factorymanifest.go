// Package factorymanifest: a port.ContextProvider that reads api-factory's API manifest
// (`factory export` → factory.api-manifest/v1) and tells the rest of the platform what a factory API is:
// which repo and design file it lives in, its Prometheus procedure label, its kind and the platform's
// default load for it (api-factory docs/design/hotspots.md §3), and the design's answer to 同时抢.
package factorymanifest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Schema: the manifest version this provider understands.
const Schema = "factory.api-manifest/v1"

// Labels set on the target.
const (
	LabelProcedure  = "procedure"           // as rpc_requests_total{procedure=…} shows it: "/" + rpc
	LabelAPIKind    = "api_kind"            // query | write
	LabelFactory    = "factory_kind"        // the manifest's kind (command, get_by_id, …)
	LabelQPS        = "default_qps"         // platform default for the kind (hotspots.md §3)
	LabelP99        = "default_p99_seconds" // platform default for the kind (hotspots.md §3)
	LabelDesignFile = "design_file"         // the design file, relative to the repo root
	LabelConcurrent = "concurrent"          // the design's 同时抢 (是 | 否 | 不确定), "" if absent
	LabelProjectDir = "project_dir"         // the factory project inside the repo ("" = repo root)
)

// Config: one manifest.
type Config struct {
	File string `yaml:"file"` // the manifest JSON (factory export --out)
	Repo string `yaml:"repo"` // forge repo id where fixes for these APIs go
	// Root: a checkout of the project (the directory `factory --project` points at); design files are read
	// from here to get 同时抢. Empty: concurrent is not set.
	Root string `yaml:"root,omitempty"`
	// ProjectDir: the project's directory inside the repo (e.g. "inventory"); design_file is reported
	// relative to the repo root.
	ProjectDir string `yaml:"project_dir,omitempty"`
	// Namespace / Name: where these APIs run, filled into targets that lack them (alerts that aggregate
	// away their labels, e.g. FactoryHotKeyLockWait's sum by (le), carry only the api label).
	Namespace string `yaml:"namespace,omitempty"`
	Name      string `yaml:"name,omitempty"`
}

// Manifest: the fields of factory.api-manifest/v1 used here.
type Manifest struct {
	Schema  string `json:"schema"`
	Adapter string `json:"adapter"`
	Project string `json:"project"`
	APIs    []API  `json:"apis"`
}

type API struct {
	ID         string `json:"id"`
	RPC        string `json:"rpc"`
	Name       string `json:"name"`
	Domain     string `json:"domain"`
	Kind       string `json:"kind"`
	Source     Loc    `json:"source"`
	SourceKind string `json:"source_kind"`
	Spec       string `json:"spec"`
}

type Loc struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

// Info: what the provider knows about one API.
type Info struct {
	API        API
	Repo       string
	DesignFile string // relative to the repo root
	Concurrent string // 是 | 否 | 不确定 | ""
	Namespace  string
	Name       string
	Labels     map[string]string
}

// Provider implements port.ContextProvider and intake.APILister. Manifests are re-read when their file
// changes (the target's pipeline may re-export after a merge).
type Provider struct {
	cfgs []Config

	mu    sync.Mutex
	files map[string]loaded
}

type loaded struct {
	at   time.Time // when it was read
	mod  time.Time
	size int64
	apis map[string]Info
	err  error
}

// ReloadEvery: design files can change without the manifest changing (a merged PR in Root): re-read
// at least this often.
var ReloadEvery = time.Minute

// New returns a provider over the given manifests.
func New(cfgs ...Config) *Provider {
	return &Provider{cfgs: cfgs, files: map[string]loaded{}}
}

// Enrich implements port.ContextProvider: a symptom whose target names a known API (or whose labels carry
// its procedure) becomes a factory-api target with repo and labels. Unknown APIs are left unchanged.
func (p *Provider) Enrich(_ context.Context, s *contract.Symptom) error {
	all, err := p.all()
	if err != nil {
		return err
	}
	var info *Info
	if s.Target.API != "" {
		if i, ok := all[s.Target.API]; ok {
			info = &i
		}
	} else if proc := s.Labels[LabelProcedure]; proc != "" {
		for _, i := range all {
			if i.Labels[LabelProcedure] == proc {
				i := i
				info = &i
				break
			}
		}
	}
	if info == nil {
		return nil
	}
	s.Target.Kind = "factory-api"
	s.Target.API = info.API.ID
	if s.Target.Repo == "" {
		s.Target.Repo = info.Repo
	}
	if s.Target.Namespace == "" {
		s.Target.Namespace = info.Namespace
	}
	if s.Target.Name == "" {
		s.Target.Name = info.Name
	}
	if s.Target.Labels == nil {
		s.Target.Labels = map[string]string{}
	}
	for k, v := range info.Labels {
		s.Target.Labels[k] = v
	}
	return nil
}

// Lookup returns what is known about one API.
func (p *Provider) Lookup(api string) (Info, bool, error) {
	all, err := p.all()
	if err != nil {
		return Info{}, false, err
	}
	i, ok := all[api]
	return i, ok, nil
}

// ConcurrentAPIs implements intake.APILister: APIs whose design says 同时抢: 是.
func (p *Provider) ConcurrentAPIs(context.Context) ([]contract.Target, error) {
	all, err := p.all()
	if err != nil {
		return nil, err
	}
	var out []contract.Target
	for _, i := range all {
		if i.Concurrent != "是" {
			continue
		}
		ls := map[string]string{}
		for k, v := range i.Labels {
			ls[k] = v
		}
		out = append(out, contract.Target{Kind: "factory-api", API: i.API.ID, Repo: i.Repo, Namespace: i.Namespace, Name: i.Name, Labels: ls})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].API < out[b].API })
	return out, nil
}

func (p *Provider) all() (map[string]Info, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]Info{}
	for _, c := range p.cfgs {
		st, err := os.Stat(c.File)
		if err != nil {
			return nil, fmt.Errorf("factorymanifest: %w", err)
		}
		l, ok := p.files[c.File]
		if !ok || !l.mod.Equal(st.ModTime()) || l.size != st.Size() || l.err != nil || time.Since(l.at) > ReloadEvery {
			l = load(c, st)
			p.files[c.File] = l
		}
		if l.err != nil {
			return nil, l.err
		}
		for id, i := range l.apis {
			if _, dup := out[id]; dup {
				return nil, fmt.Errorf("factorymanifest: API %s is in more than one manifest", id)
			}
			out[id] = i
		}
	}
	return out, nil
}

func load(c Config, st os.FileInfo) loaded {
	l := loaded{at: time.Now(), mod: st.ModTime(), size: st.Size()}
	b, err := os.ReadFile(c.File)
	if err != nil {
		l.err = fmt.Errorf("factorymanifest: %w", err)
		return l
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		l.err = fmt.Errorf("factorymanifest: %s: %w", c.File, err)
		return l
	}
	if m.Schema != Schema {
		l.err = fmt.Errorf("factorymanifest: %s: schema %q, want %s", c.File, m.Schema, Schema)
		return l
	}
	l.apis = map[string]Info{}
	for _, a := range m.APIs {
		l.apis[a.ID] = info(c, a)
	}
	return l
}

func info(c Config, a API) Info {
	design := a.Source.Path
	if c.ProjectDir != "" && design != "" {
		design = path.Join(c.ProjectDir, design)
	}
	concurrent := ""
	if c.Root != "" && a.SourceKind == "design" && a.Source.Path != "" {
		concurrent = readConcurrent(filepath.Join(c.Root, filepath.FromSlash(a.Source.Path)))
	}
	kind := APIKind(a.Kind)
	qps, p99 := Defaults(kind, concurrent)
	ls := map[string]string{
		LabelProcedure:  "/" + a.RPC,
		LabelAPIKind:    kind,
		LabelFactory:    a.Kind,
		LabelDesignFile: design,
		LabelConcurrent: concurrent,
		LabelProjectDir: c.ProjectDir,
	}
	if qps > 0 {
		ls[LabelQPS] = strconv.Itoa(qps)
		ls[LabelP99] = strconv.FormatFloat(p99, 'f', -1, 64)
	}
	return Info{API: a, Repo: c.Repo, DesignFile: design, Concurrent: concurrent, Namespace: c.Namespace, Name: c.Name, Labels: ls}
}

// APIKind: query | write from the manifest's kind ("" for kinds this version does not know).
func APIKind(k string) string {
	switch k {
	case "get_by_id", "list_all", "list_keyset", "top_n", "compute", "pick_per_key", "group":
		return "query"
	case "command", "machine", "message", "custom":
		return "write"
	}
	return ""
}

// Defaults: the platform's default QPS and p99 (seconds) for an API kind (api-factory
// docs/design/hotspots.md §3; the same as slo-platform's default SLOs).
func Defaults(apiKind, concurrent string) (qps int, p99 float64) {
	switch {
	case apiKind == "query":
		return 50, 0.3
	case apiKind == "write" && concurrent == "是":
		return 200, 0.5
	case apiKind == "write":
		return 20, 0.5
	}
	return 0, 0
}

// readConcurrent: the top-level 同时抢 of a design file ("" when absent or unreadable).
func readConcurrent(file string) string {
	b, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return ""
	}
	v, ok := doc["同时抢"]
	if !ok || v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case bool: // a YAML 1.1 reader would not do this for 是/否, but be explicit
		if x {
			return "是"
		}
		return "否"
	default:
		return fmt.Sprint(x)
	}
}
