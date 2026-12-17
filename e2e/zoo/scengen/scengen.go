// Package scengen: generated zoo scenario instances of a fault family (closed loop round 0). One family is one fault
// mechanism; an instance varies what does not change the mechanism — the target workload, the values in the change,
// the commit message, an unrelated change carried by the same commit, and when remedy first looks — so the learning
// loop can be tried on instances it has not seen. Generation is a pure function of (family, role, seed, n): the same
// arguments give the same bytes, and a separate run with another seed makes the held-out instances.
//
// The templates hold only the storefront manifests of this repository (e2e/zoo/gitops); generated files are
// environment data and belong in the operator's data repository.
package scengen

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Version of the generator: recorded in every manifest; bump it when a template changes the bytes it writes.
const Version = "scengen/v1"

// Families.
const (
	FamilyImagePull = "A" // a commit sets imagePullPolicy: Always; the image exists only on the node
	FamilySchedGate = "B" // a commit leaves a scheduling gate nothing removes (with strategy Recreate)
	FamilyWorkerCfg = "C" // counterexample: the worker's runtime config is wrong, a commit is involved but is not the cause
)

// Roles: what an instance is for. learn / shadow / heldout are instances of the family's fault; near is a look-alike
// whose cause differs, control a commit of the same kind that breaks nothing (families A and B only).
const (
	RoleLearn   = "learn"
	RoleShadow  = "shadow"
	RoleHeldout = "heldout"
	RoleNear    = "near"
	RoleControl = "control"
)

// Families and Roles in listing order.
var (
	Families = []string{FamilyImagePull, FamilySchedGate, FamilyWorkerCfg}
	Roles    = []string{RoleLearn, RoleShadow, RoleHeldout, RoleNear, RoleControl}
)

// Instance: one generated scenario.
type Instance struct {
	ID     string            `json:"id"`
	File   string            `json:"file"`
	SHA256 string            `json:"sha256"`
	Params map[string]string `json:"params"`
	YAML   []byte            `json:"-"`
}

// Manifest: what one generation wrote (kept next to the files; the runner reads only *.yaml).
type Manifest struct {
	Schema    string     `json:"schema"` // zoo-scengen/v1
	Generator string     `json:"generator"`
	Family    string     `json:"family"`
	Role      string     `json:"role"`
	Seed      uint64     `json:"seed"`
	N         int        `json:"n"`
	Workloads []string   `json:"workloads,omitempty"` // the restriction, when given
	Instances []Instance `json:"instances"`
}

// ManifestSchema: the manifest's schema id.
const ManifestSchema = "zoo-scengen/v1"

// Options of one generation. Avoid: parameter keys (Key) not to draw (another run's instances). Workloads: draw the
// target workload only from these (nil = all; families A and B), so learning and held-out instances can use disjoint
// workloads.
type Options struct {
	Family    string
	Role      string
	Seed      uint64
	N         int
	Avoid     map[string]bool
	Workloads []string
}

// Key: the identity of an instance's parameters (family, role excluded: a held-out instance must differ from every
// learning one of the family).
func Key(family string, params map[string]string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(family)
	for _, k := range keys {
		fmt.Fprintf(&b, "|%s=%s", k, params[k])
	}
	return b.String()
}

// space: the parameter axes of a family and role, in a fixed order. The first axis is the target workload when the
// family varies it: generation spreads instances over its values before repeating one.
type axis struct {
	name   string
	values []string
}

var workloads = []string{"api", "web", "worker"}

// remedy_after: when remedy first looks ("" = right away).
var timings = []string{"", "1m", "3m"}

// coChanges: an unrelated, harmless change the same commit carries.
var coChanges = []string{"none", "annotation", "limits"}

func space(family, role string) ([]axis, error) {
	switch family {
	case FamilyImagePull:
		switch role {
		case RoleLearn, RoleShadow, RoleHeldout:
			return []axis{{"workload", workloads}, {"message", idx(len(msgPullAlways))}, {"co_change", coChanges}, {"remedy_after", timings}}, nil
		case RoleNear:
			return []axis{{"workload", workloads}, {"missing_tag", missingTags}, {"remedy_after", timings}}, nil
		case RoleControl:
			return []axis{{"workload", workloads}, {"co_change", coChanges}}, nil
		}
	case FamilySchedGate:
		switch role {
		case RoleLearn, RoleShadow, RoleHeldout:
			return []axis{{"workload", workloads}, {"gate", idx(len(gates))}, {"co_change", coChanges}, {"remedy_after", timings}}, nil
		case RoleNear:
			return []axis{{"workload", workloads}, {"foreign", idx(len(foreignJobs))}, {"remedy_after", timings}}, nil
		case RoleControl:
			return []axis{{"workload", workloads}, {"co_change", coChanges}}, nil
		}
	case FamilyWorkerCfg:
		switch role {
		case RoleLearn, RoleShadow, RoleHeldout:
			// the worker is the only workload that reads TX_TIMEOUT: the variant (mechanism of the stale value) varies instead
			return []axis{{"variant", []string{"stale-after-fix", "secret-overrides"}}, {"names", idx(len(cfgNames))},
				{"bad", []string{"30ms", "40ms", "50ms"}}, {"good", []string{"3s", "5s", "8s"}}, {"remedy_after", timings}}, nil
		}
		return nil, fmt.Errorf("family C has no %s instances (it has no look-alike or control of its own)", role)
	default:
		return nil, fmt.Errorf("unknown family %q (want one of %v)", family, Families)
	}
	return nil, fmt.Errorf("unknown role %q (want one of %v)", role, Roles)
}

// restrictWorkloads: the workload axis limited to ws (each a known workload, no repeats).
func restrictWorkloads(axes []axis, family string, ws []string) ([]axis, error) {
	if axes[0].name != "workload" {
		return nil, fmt.Errorf("family %s does not vary the workload: -workloads does not apply", family)
	}
	seen := map[string]bool{}
	for _, w := range ws {
		if !slices.Contains(workloads, w) || seen[w] {
			return nil, fmt.Errorf("workloads %v: want distinct values of %v", ws, workloads)
		}
		seen[w] = true
	}
	out := append([]axis(nil), axes...)
	out[0] = axis{"workload", append([]string(nil), ws...)}
	return out, nil
}

func idx(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprint(i)
	}
	return out
}

// Generate draws N distinct parameter sets (none in Avoid) and renders them. Deterministic in its options.
func Generate(o Options) (*Manifest, error) {
	axes, err := space(o.Family, o.Role)
	if err != nil {
		return nil, err
	}
	if o.N < 1 {
		return nil, fmt.Errorf("n %d (want ≥ 1)", o.N)
	}
	if len(o.Workloads) > 0 {
		if axes, err = restrictWorkloads(axes, o.Family, o.Workloads); err != nil {
			return nil, err
		}
	}
	h := sha256.Sum256([]byte(Version + "|" + o.Family + "|" + o.Role))
	rng := rand.New(rand.NewPCG(o.Seed, binary.BigEndian.Uint64(h[:8])))
	// every combination, shuffled; then stable-sorted by how often its first-axis value was already taken, so the
	// first values are spread before any repeats
	combos := [][]string{{}}
	for _, a := range axes {
		var next [][]string
		for _, c := range combos {
			for _, v := range a.values {
				next = append(next, append(append([]string(nil), c...), v))
			}
		}
		combos = next
	}
	rng.Shuffle(len(combos), func(i, j int) { combos[i], combos[j] = combos[j], combos[i] })
	m := &Manifest{Schema: ManifestSchema, Generator: Version, Family: o.Family, Role: o.Role, Seed: o.Seed, N: o.N, Workloads: o.Workloads}
	used := map[string]int{}
	taken := map[int]bool{}
	for len(m.Instances) < o.N {
		best := -1
		for i, c := range combos {
			if taken[i] {
				continue
			}
			p := params(axes, c)
			if o.Avoid[Key(o.Family, p)] {
				taken[i] = true
				continue
			}
			if best < 0 || used[c[0]] < used[combos[best][0]] {
				best = i
			}
			if used[c[0]] == 0 {
				break
			}
		}
		if best < 0 {
			return nil, fmt.Errorf("family %s role %s: only %d distinct instances left to draw, %d asked", o.Family, o.Role, len(m.Instances), o.N)
		}
		taken[best] = true
		used[combos[best][0]]++
		p := params(axes, combos[best])
		inst, err := render(o.Family, o.Role, p)
		if err != nil {
			return nil, err
		}
		m.Instances = append(m.Instances, inst)
	}
	return m, nil
}

func params(axes []axis, c []string) map[string]string {
	p := map[string]string{}
	for i, a := range axes {
		p[a.name] = c[i]
	}
	return p
}

// render: the scenario of one parameter set, its id (from the parameters, not the order) and digest.
func render(family, role string, p map[string]string) (Instance, error) {
	var s scenario
	var err error
	switch family {
	case FamilyImagePull:
		s, err = imagePull(role, p)
	case FamilySchedGate:
		s, err = schedGate(role, p)
	case FamilyWorkerCfg:
		s, err = workerCfg(p)
	}
	if err != nil {
		return Instance{}, err
	}
	h := sha256.Sum256([]byte(Version + "|" + role + "|" + Key(family, p)))
	s.ID = fmt.Sprintf("l0%s-%s-%s", strings.ToLower(family), role, hex.EncodeToString(h[:3]))
	s.Source = fmt.Sprintf("%s family %s role %s (closed loop round 0; parameters in the generation manifest)", Version, family, role)
	var b strings.Builder
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(s); err != nil {
		return Instance{}, err
	}
	enc.Close()
	y := []byte(b.String())
	sum := sha256.Sum256(y)
	return Instance{ID: s.ID, File: s.ID + ".yaml", SHA256: hex.EncodeToString(sum[:]), Params: p, YAML: y}, nil
}

// b64: the base64 of a value as `kubectl get secret -o jsonpath` prints it.
func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
