// Package apifactory: the api-factory fixer plugin (executable remedy-fixer-api-factory). It lands a
// FixSpec in an api-factory design book (design/<领域>/<API>.yaml, 领域.yaml), in the design language
// of docs/design-language.md, with a minimal diff. It never fills a value a human must decide: those
// are written as the literal `待确认`, which the factory's gate refuses until a reviewer fills it.
package apifactory

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Pending: the placeholder a human must replace before merging.
const Pending = "待确认"

// ProposalField: the Fields key carrying the proposal id (written into `# remedy: <id>` comments).
const ProposalField = "remedy_proposal"

// Op names.
const (
	OpSet            = "set"
	OpSetLoad        = "set-load"
	OpAppendExample  = "append-example"
	OpAddRule        = "add-rule"
	OpAddDomainValue = "add-domain-value"
)

// Ops: the supported change ops (capabilities).
func Ops() []string {
	return []string{OpSet, OpSetLoad, OpAppendExample, OpAddRule, OpAddDomainValue}
}

// Handle answers one plugin/v1 request.
func Handle(req contract.PluginRequest) contract.PluginResponse {
	fail := func(err error) contract.PluginResponse {
		return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: false, Error: err.Error()}
	}
	if req.Schema != contract.SchemaPlugin {
		return fail(fmt.Errorf("schema %q, want %s", req.Schema, contract.SchemaPlugin))
	}
	switch req.Op {
	case "capabilities":
		return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, Ops: Ops()}
	case "apply":
		if req.Change == nil || req.Workdir == "" {
			return fail(fmt.Errorf("apply needs workdir and change"))
		}
		var target contract.Target
		if req.Target != nil {
			target = *req.Target
		}
		files, summary, err := Apply(req.Workdir, target, *req.Change)
		if err != nil {
			return fail(err)
		}
		return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, FilesChanged: files, Summary: summary}
	default:
		return fail(fmt.Errorf("unknown op %q (capabilities | apply)", req.Op))
	}
}

// Apply lands change in the checkout at workdir; returns the changed files (relative) and a summary.
func Apply(workdir string, target contract.Target, change contract.FixSpec) ([]string, string, error) {
	pid, _ := change.Fields[ProposalField].(string)
	e := &editor{workdir: workdir, target: target, change: change, proposal: pid}
	var rel, summary string
	var err error
	switch change.Op {
	case OpSet:
		rel, summary, err = e.set()
	case OpSetLoad:
		rel, summary, err = e.setLoad()
	case OpAppendExample:
		rel, summary, err = e.appendExample()
	case OpAddRule:
		rel, summary, err = e.addRule()
	case OpAddDomainValue:
		rel, summary, err = e.addDomainValue()
	default:
		return nil, "", fmt.Errorf("unsupported op %q (supported: %s)", change.Op, strings.Join(Ops(), ", "))
	}
	if err != nil {
		return nil, "", err
	}
	return []string{filepath.ToSlash(rel)}, summary, nil
}

type editor struct {
	workdir  string
	target   contract.Target
	change   contract.FixSpec
	proposal string
}

// remedyNote: the short marker comment.
func (e *editor) remedyNote() string {
	if e.proposal == "" {
		return "remedy"
	}
	return "remedy: " + e.proposal
}

// inside: path p (relative or absolute) resolved inside the workdir.
func (e *editor) inside(p string) (string, string, error) {
	abs := p
	if !filepath.IsAbs(p) {
		abs = filepath.Join(e.workdir, p)
	}
	abs = filepath.Clean(abs)
	rel, err := filepath.Rel(e.workdir, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("file %q is outside the checkout", p)
	}
	return abs, rel, nil
}

// apiFile: the design file of the target API (change.File, else found from target.API).
func (e *editor) apiFile() (string, string, error) {
	if e.change.File != "" {
		abs, rel, err := e.inside(e.change.File)
		if err != nil {
			return "", "", err
		}
		if _, err := os.Stat(abs); err != nil {
			return "", "", fmt.Errorf("design file %s: %v", rel, err)
		}
		return abs, rel, nil
	}
	if e.target.API == "" {
		return "", "", fmt.Errorf("change has no file and target has no api")
	}
	domain, name, err := splitAPI(e.target.API)
	if err != nil {
		return "", "", err
	}
	suffix := string(filepath.Separator) + filepath.Join("design", domain, name+".yaml")
	var found []string
	err = filepath.WalkDir(e.workdir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules" || d.Name() == "vendor") {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(p, suffix) {
			found = append(found, p)
		}
		return nil
	})
	if err != nil {
		return "", "", err
	}
	switch len(found) {
	case 0:
		return "", "", fmt.Errorf("no design file for %s (looked for */design/%s/%s.yaml)", e.target.API, domain, name)
	case 1:
		return e.inside(found[0])
	default:
		sort.Strings(found)
		return "", "", fmt.Errorf("several design files for %s: %s (set change.file)", e.target.API, strings.Join(found, ", "))
	}
}

// splitAPI: "inventory.adjust-stock" → ("inventory", "AdjustStock").
func splitAPI(api string) (string, string, error) {
	domain, rest, ok := strings.Cut(api, ".")
	if !ok || domain == "" || rest == "" || strings.ContainsAny(api, `/\`) {
		return "", "", fmt.Errorf("api id %q: want <领域>.<api-name>", api)
	}
	var b strings.Builder
	for _, part := range strings.FieldsFunc(rest, func(r rune) bool { return r == '-' || r == '_' }) {
		rs := []rune(part)
		rs[0] = unicode.ToUpper(rs[0])
		b.WriteString(string(rs))
	}
	return domain, b.String(), nil
}

func apiName(d *doc) string {
	if n := get(d.root, "API"); n != nil {
		return n.Value
	}
	return strings.TrimSuffix(filepath.Base(d.path), ".yaml")
}

// fieldString: a string field (numbers are formatted).
func fieldString(f map[string]any, key string) string {
	switch v := f[key].(type) {
	case string:
		return v
	case nil:
		return ""
	case float64:
		return trimFloat(v)
	case json.Number:
		return v.String()
	default:
		return fmt.Sprint(v)
	}
}

func trimFloat(v float64) string {
	s := fmt.Sprintf("%.6f", v)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	return s
}

func fieldNumber(f map[string]any, key string) (float64, bool) {
	switch v := f[key].(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		x, err := v.Float64()
		return x, err == nil
	}
	return 0, false
}
