// Command scengen: generate zoo scenario instances of a fault family (closed loop round 0; package scengen).
//
//	go run ./e2e/zoo/scengen/cmd/scengen -family A -role learn -seed 101 -n 3 -out DIR [-workloads api,web] [-avoid M.json,…]
//
// Writes DIR/<id>.yaml per instance, DIR/manifest-<family>-<role>-<seed>.json (parameters, digests) and
// DIR/ids-<family>-<role>-<seed>.txt (the ids alone, to queue them without reading the parameters). Never overwrites a
// file. -avoid: manifests of other generations whose parameter sets must not be drawn again (a held-out run avoids
// the learning instances). Generated files are environment data: write them to the operator's data repository.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/MIERAI/remedy-platform/e2e/zoo/scengen"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "scengen:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("scengen", flag.ContinueOnError)
	family := fs.String("family", "", "fault family: A (image pull policy), B (scheduling gate), C (worker config counterexample)")
	role := fs.String("role", "", "learn | shadow | heldout | near | control (near / control: families A and B)")
	seed := fs.Uint64("seed", 0, "random seed (required, ≥ 1; record it)")
	n := fs.Int("n", 3, "instances")
	out := fs.String("out", "", "output directory (created; existing files are never overwritten)")
	avoid := fs.String("avoid", "", "manifests (comma-separated) whose parameter sets are not drawn again")
	quiet := fs.Bool("q", false, "print only the counts, not the ids")
	wl := fs.String("workloads", "", "families A and B: draw the target workload only from these (comma-separated, e.g. api,web)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *family == "" || *role == "" || *seed == 0 || *out == "" || fs.NArg() > 0 {
		return errors.New("usage: scengen -family A|B|C -role ROLE -seed N -n N -out DIR [-workloads W,…] [-avoid M.json,…]")
	}
	o := scengen.Options{Family: strings.ToUpper(*family), Role: *role, Seed: *seed, N: *n, Avoid: map[string]bool{}}
	for _, w := range strings.Split(*wl, ",") {
		if w = strings.TrimSpace(w); w != "" {
			o.Workloads = append(o.Workloads, w)
		}
	}
	for _, p := range strings.Split(*avoid, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var m scengen.Manifest
		if err := json.Unmarshal(b, &m); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		if m.Schema != scengen.ManifestSchema {
			return fmt.Errorf("%s: schema %q (want %s)", p, m.Schema, scengen.ManifestSchema)
		}
		for _, in := range m.Instances {
			o.Avoid[scengen.Key(m.Family, in.Params)] = true
		}
	}
	m, err := scengen.Generate(o)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	base := fmt.Sprintf("%s-%s-%d", o.Family, o.Role, o.Seed)
	mj, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	var ids strings.Builder
	files := map[string][]byte{"manifest-" + base + ".json": append(mj, '\n')}
	for _, in := range m.Instances {
		files[in.File] = in.YAML
		ids.WriteString(in.ID + "\n")
	}
	files["ids-"+base+".txt"] = []byte(ids.String())
	for name := range files {
		if _, err := os.Stat(filepath.Join(*out, name)); err == nil {
			return fmt.Errorf("%s exists: not overwritten (another seed, or another directory)", filepath.Join(*out, name))
		}
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(*out, name), b, 0o644); err != nil {
			return err
		}
	}
	fmt.Printf("%d instance(s) of family %s, role %s, seed %d (%s) in %s\n", len(m.Instances), o.Family, o.Role, o.Seed, scengen.Version, *out)
	if !*quiet {
		fmt.Print(ids.String())
	}
	return nil
}
