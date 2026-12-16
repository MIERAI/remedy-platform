package scengen

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// every family × role it has
func allOptions(seed uint64, n int) []Options {
	var out []Options
	for _, f := range Families {
		for _, r := range Roles {
			if _, err := space(f, r); err == nil {
				out = append(out, Options{Family: f, Role: r, Seed: seed, N: n})
			}
		}
	}
	return out
}

func TestDeterministicAndDistinct(t *testing.T) {
	for _, o := range allOptions(7, 3) {
		a, err := Generate(o)
		if err != nil {
			t.Fatalf("%+v: %v", o, err)
		}
		b, _ := Generate(o)
		ids := map[string]bool{}
		keys := map[string]bool{}
		for i, in := range a.Instances {
			if !bytes.Equal(in.YAML, b.Instances[i].YAML) || in.ID != b.Instances[i].ID {
				t.Errorf("%s/%s: not deterministic", o.Family, o.Role)
			}
			if ids[in.ID] || keys[Key(o.Family, in.Params)] {
				t.Errorf("%s/%s: duplicate %s", o.Family, o.Role, in.ID)
			}
			ids[in.ID], keys[Key(o.Family, in.Params)] = true, true
			if !strings.HasPrefix(in.ID, "l0"+strings.ToLower(o.Family)+"-"+o.Role+"-") {
				t.Errorf("id %s", in.ID)
			}
		}
		// the first axis (workload / variant) is spread before repeating
		if w := a.Instances[0].Params["workload"]; w != "" && w == a.Instances[1].Params["workload"] {
			t.Errorf("%s/%s: first two instances on the same workload %s", o.Family, o.Role, w)
		}
	}
	// another seed draws other instances
	a, _ := Generate(Options{Family: "A", Role: RoleLearn, Seed: 1, N: 3})
	b, _ := Generate(Options{Family: "A", Role: RoleLearn, Seed: 2, N: 3})
	if a.Instances[0].ID == b.Instances[0].ID && a.Instances[1].ID == b.Instances[1].ID && a.Instances[2].ID == b.Instances[2].ID {
		t.Error("seeds 1 and 2 drew the same instances")
	}
}

func TestAvoid(t *testing.T) {
	learn, _ := Generate(Options{Family: "B", Role: RoleLearn, Seed: 3, N: 5})
	avoid := map[string]bool{}
	for _, in := range learn.Instances {
		avoid[Key("B", in.Params)] = true
	}
	held, err := Generate(Options{Family: "B", Role: RoleHeldout, Seed: 4, N: 5, Avoid: avoid})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range held.Instances {
		if avoid[Key("B", in.Params)] {
			t.Errorf("held-out %s repeats a learning instance", in.ID)
		}
	}
	if _, err := Generate(Options{Family: "A", Role: RoleControl, Seed: 1, N: 10}); err == nil {
		t.Error("10 controls of A drawn from 9 combinations")
	}
	for _, bad := range []Options{{Family: "C", Role: RoleNear, Seed: 1, N: 1}, {Family: "D", Role: RoleLearn, Seed: 1, N: 1},
		{Family: "A", Role: "exam", Seed: 1, N: 1}, {Family: "A", Role: RoleLearn, Seed: 1, N: 0}} {
		if _, err := Generate(bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

type gitDoc struct {
	Inject struct {
		Steps []step `yaml:"steps"`
	} `yaml:"inject"`
	Counterfactual *counterfactual `yaml:"counterfactual"`
}

// TestReplacementsApply: every git step's replacements apply, in order, to the storefront base files of this
// repository (each old text exactly once), and the counterfactual's to the result.
func TestReplacementsApply(t *testing.T) {
	for _, o := range allOptions(11, 6) {
		m, err := Generate(o)
		if err != nil {
			if strings.Contains(err.Error(), "distinct instances left") {
				o.N = 3
				if m, err = Generate(o); err != nil {
					t.Fatal(err)
				}
			} else {
				t.Fatal(err)
			}
		}
		for _, in := range m.Instances {
			var d gitDoc
			if err := yaml.Unmarshal(in.YAML, &d); err != nil {
				t.Fatalf("%s: %v", in.ID, err)
			}
			files := map[string]string{}
			apply := func(steps []step, what string) {
				for _, st := range steps {
					if st.Git == nil {
						continue
					}
					c, ok := files[st.Git.File]
					if !ok {
						b, err := os.ReadFile(filepath.Join("..", "gitops", filepath.FromSlash(st.Git.File)))
						if err != nil {
							t.Fatalf("%s: %v", in.ID, err)
						}
						c = string(b)
					}
					for _, r := range st.Git.Replace {
						if n := strings.Count(c, r.Old); n != 1 {
							t.Errorf("%s %s (%v): %q occurs %d times in %s", in.ID, what, in.Params, r.Old, n, st.Git.File)
							continue
						}
						c = strings.Replace(c, r.Old, r.New, 1)
					}
					var probe any
					if err := yaml.NewDecoder(strings.NewReader(c)).Decode(&probe); err != nil {
						t.Errorf("%s %s: %s no longer parses: %v", in.ID, what, st.Git.File, err)
					}
					files[st.Git.File] = c
				}
			}
			apply(d.Inject.Steps, "inject")
			if d.Counterfactual != nil {
				apply(d.Counterfactual.Steps, "counterfactual")
			}
		}
	}
}

func TestWorkloadRestriction(t *testing.T) {
	for _, f := range []string{"A", "B"} {
		for _, r := range Roles {
			m, err := Generate(Options{Family: f, Role: r, Seed: 9, N: 2, Workloads: []string{"api", "web"}})
			if err != nil {
				t.Fatalf("%s/%s: %v", f, r, err)
			}
			got := map[string]bool{}
			for _, in := range m.Instances {
				got[in.Params["workload"]] = true
			}
			if len(got) != 2 || !got["api"] || !got["web"] {
				t.Errorf("%s/%s: workloads %v", f, r, got)
			}
		}
	}
	// unrestricted: the same bytes as before the option existed (nil = all)
	a, _ := Generate(Options{Family: "A", Role: RoleLearn, Seed: 101, N: 3})
	b, _ := Generate(Options{Family: "A", Role: RoleLearn, Seed: 101, N: 3, Workloads: nil})
	if a.Instances[0].ID != b.Instances[0].ID || a.Workloads != nil {
		t.Error("nil restriction changed the draw")
	}
	for _, bad := range []Options{
		{Family: "C", Role: RoleLearn, Seed: 1, N: 1, Workloads: []string{"worker"}},
		{Family: "A", Role: RoleLearn, Seed: 1, N: 1, Workloads: []string{"db"}},
		{Family: "A", Role: RoleLearn, Seed: 1, N: 1, Workloads: []string{"api", "api"}},
		{Family: "A", Role: RoleControl, Seed: 1, N: 7, Workloads: []string{"api", "web"}}, // 6 combinations
	} {
		if _, err := Generate(bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}
