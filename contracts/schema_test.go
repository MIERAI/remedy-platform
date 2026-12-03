package contracts

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

type node = map[string]any

// TestSchemasMatchStructs walks each schema next to its Go type: every struct's property names must
// equal its json tags, required must equal the fields without omitempty, and nested structs are
// followed through $ref / items / additionalProperties.
func TestSchemasMatchStructs(t *testing.T) {
	for _, tc := range []struct {
		file string
		ptr  string // "" = the root; otherwise a $defs name
		typ  reflect.Type
	}{
		{"symptom", "", reflect.TypeOf(contract.Symptom{})},
		{"diagnosis", "", reflect.TypeOf(contract.Diagnosis{})},
		{"proposal", "", reflect.TypeOf(contract.Proposal{})},
		{"outcome", "", reflect.TypeOf(contract.Outcome{})},
		{"case", "", reflect.TypeOf(contract.Case{})},
		{"rule", "", reflect.TypeOf(contract.Rule{})},
		{"plugin", "PluginRequest", reflect.TypeOf(contract.PluginRequest{})},
		{"plugin", "PluginResponse", reflect.TypeOf(contract.PluginResponse{})},
	} {
		t.Run(tc.file+"/"+tc.ptr, func(t *testing.T) {
			data, err := FS.ReadFile(tc.file + ".schema.json")
			if err != nil {
				t.Fatal(err)
			}
			var root node
			if err := json.Unmarshal(data, &root); err != nil {
				t.Fatal(err)
			}
			if root["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
				t.Errorf("$schema: %v", root["$schema"])
			}
			n := root
			if tc.ptr != "" {
				n = def(t, root, tc.ptr)
			}
			w := walker{t: t, root: root, seen: map[reflect.Type]bool{}}
			w.object(tc.file, n, tc.typ)
			// The schema const must be the contract's schema id.
			if c, ok := n["properties"].(node)["schema"].(node)["const"]; !ok || !strings.HasPrefix(c.(string), tc.file+"/") {
				t.Errorf("schema const: %v", c)
			}
		})
	}
}

func def(t *testing.T, root node, name string) node {
	t.Helper()
	defs, _ := root["$defs"].(node)
	d, ok := defs[name].(node)
	if !ok {
		t.Fatalf("missing $defs/%s", name)
	}
	return d
}

type walker struct {
	t    *testing.T
	root node
	seen map[reflect.Type]bool
}

var timeType = reflect.TypeOf(time.Time{})

func (w walker) resolve(n node) node {
	if ref, ok := n["$ref"].(string); ok {
		return def(w.t, w.root, strings.TrimPrefix(ref, "#/$defs/"))
	}
	return n
}

func (w walker) object(path string, n node, typ reflect.Type) {
	if w.seen[typ] {
		return
	}
	w.seen[typ] = true
	props, _ := n["properties"].(node)
	if props == nil {
		w.t.Errorf("%s: no properties for %s", path, typ)
		return
	}
	var tags, required []string
	fields := map[string]reflect.Type{}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			w.t.Errorf("%s: field %s.%s has no json name", path, typ, f.Name)
			continue
		}
		tags = append(tags, name)
		fields[name] = f.Type
		if !strings.Contains(opts, "omitempty") {
			required = append(required, name)
		}
	}
	var names []string
	for k := range props {
		names = append(names, k)
	}
	if got, want := sorted(names), sorted(tags); !reflect.DeepEqual(got, want) {
		w.t.Errorf("%s (%s): schema properties %v, struct json tags %v", path, typ, got, want)
	}
	var req []string
	if r, ok := n["required"].([]any); ok {
		for _, x := range r {
			req = append(req, x.(string))
		}
	}
	if got, want := sorted(req), sorted(required); !reflect.DeepEqual(got, want) {
		w.t.Errorf("%s (%s): schema required %v, struct fields without omitempty %v", path, typ, got, want)
	}
	if n["additionalProperties"] != false {
		w.t.Errorf("%s (%s): additionalProperties must be false", path, typ)
	}
	for name, ft := range fields {
		p, ok := props[name].(node)
		if ok {
			w.value(path+"."+name, p, ft)
		}
	}
}

func (w walker) value(path string, n node, typ reflect.Type) {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	n = w.resolve(n)
	switch {
	case typ == timeType:
		if n["type"] != "string" || n["format"] != "date-time" {
			w.t.Errorf("%s: time must be a date-time string", path)
		}
	case typ.Kind() == reflect.Struct:
		w.object(path, n, typ)
	case typ.Kind() == reflect.Slice:
		if n["type"] != "array" {
			w.t.Errorf("%s: want array", path)
			return
		}
		w.value(path+"[]", n["items"].(node), typ.Elem())
	case typ.Kind() == reflect.Map:
		if n["type"] != "object" {
			w.t.Errorf("%s: want object", path)
			return
		}
		if ap, ok := n["additionalProperties"].(node); ok {
			w.value(path+"{}", ap, typ.Elem())
		}
	case typ.Kind() == reflect.String:
		if _, isConst := n["const"]; !isConst && n["type"] != "string" {
			w.t.Errorf("%s: want string", path)
		}
	case typ.Kind() == reflect.Float64:
		if n["type"] != "number" {
			w.t.Errorf("%s: want number", path)
		}
	case typ.Kind() == reflect.Int:
		if n["type"] != "integer" {
			w.t.Errorf("%s: want integer", path)
		}
	case typ.Kind() == reflect.Bool:
		if n["type"] != "boolean" {
			w.t.Errorf("%s: want boolean", path)
		}
	}
}

func sorted(s []string) []string {
	out := append([]string{}, s...)
	sort.Strings(out)
	return out
}

// Every schema states the contract minor version (contract.ContractVersion) for consumers that only see the JSON.
func TestSchemasStateContractVersion(t *testing.T) {
	files, err := FS.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		data, err := FS.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		var root node
		if err := json.Unmarshal(data, &root); err != nil {
			t.Fatal(err)
		}
		c, _ := root["$comment"].(string)
		if !strings.HasPrefix(c, "contract version "+contract.ContractVersion+" ") {
			t.Errorf("%s: $comment %q does not state contract version %s", f.Name(), c, contract.ContractVersion)
		}
	}
}
