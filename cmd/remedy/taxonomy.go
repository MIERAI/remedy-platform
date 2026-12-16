package main

// remedy taxonomy: the two-axis vocabulary (internal/decide) for evaluation. `expect` reads labeled scenarios
// (TSV with a header naming at least id, W, O; optional W_alt, O_alt) and prints, per row, the actions the platform
// is expected to take for the label (axisrules.Expected over every accepted W × O pair), with model-filled template
// fixes proposed (pr) and demoted to suggestions (suggest). `names` lists the new category names with the 1.1
// category each is scored as under the old labels; `axes` the axes each category implies.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

func init() {
	register("taxonomy", "两轴词表: expect(标注 TSV → 期望的处理) | names(新类别 → 旧类别) | legacy(按 W 换算的旧类别)", func(args []string) error {
		return runTaxonomy(os.Stdin, os.Stdout, args)
	})
}

func runTaxonomy(in io.Reader, out io.Writer, args []string) error {
	if len(args) == 1 && args[0] == "axes" {
		var cats []string
		for c := range axisrules.Legacy {
			cats = append(cats, c)
		}
		for c := range axisrules.NewCategories {
			cats = append(cats, c)
		}
		sort.Strings(cats)
		fmt.Fprintln(out, "category\tW\tO")
		for _, c := range cats {
			a, _ := axisrules.AxesOf(c)
			fmt.Fprintf(out, "%s\t%s\t%s\n", c, a.Where, a.Origin)
		}
		return nil
	}
	if len(args) == 1 && args[0] == "names" {
		names := make([]string, 0, len(axisrules.NewCategories))
		for n := range axisrules.NewCategories {
			names = append(names, n)
		}
		sort.Strings(names)
		fmt.Fprintln(out, "category\tlegacy")
		for _, n := range names {
			fmt.Fprintf(out, "%s\t%s\n", n, axisrules.NewCategories[n].Legacy)
		}
		return nil
	}
	if len(args) == 1 && args[0] == "legacy" {
		names := make([]string, 0, len(axisrules.NewCategories))
		for n := range axisrules.NewCategories {
			names = append(names, n)
		}
		sort.Strings(names)
		fmt.Fprintln(out, "category\twhere\tlegacy")
		for _, n := range names {
			for _, w := range decide.Wheres {
				if l := axisrules.LegacyNameFor(n, string(w)); l != axisrules.LegacyName(n) {
					fmt.Fprintf(out, "%s\t%s\t%s\n", n, w, l)
				}
			}
		}
		return nil
	}
	vocab := decide.VocabV1
	if len(args) == 3 && args[0] == "expect" && args[1] == "-vocab" {
		v, err := decide.ParseVocab(args[2])
		if err != nil {
			return err
		}
		vocab, args = v, args[:1]
	}
	if len(args) != 1 || args[0] != "expect" {
		return errors.New("usage: remedy taxonomy expect [-vocab v0.2|v0.3|v0.4] < labels.tsv   (columns id, W, O[, W_alt, O_alt]; prints id, expected_pr, expected_suggest; -vocab v0.2 accepts W admission, -vocab v0.3 / v0.4 also node_component)\n" +
			"       remedy taxonomy names                (new category names and the 1.1 category each is scored as)\n" +
			"       remedy taxonomy axes                 (the axes every category implies; empty = not implied)\n" +
			"       remedy taxonomy legacy               (new category × where whose 1.1 category differs from names)")
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	col := map[string]int{}
	fmt.Fprintln(out, "id\texpected_pr\texpected_suggest")
	for line := 0; sc.Scan(); line++ {
		f := strings.Split(sc.Text(), "\t")
		if line == 0 {
			for i, h := range f {
				col[h] = i
			}
			for _, need := range []string{"id", "W", "O"} {
				if _, ok := col[need]; !ok {
					return fmt.Errorf("header lacks column %s", need)
				}
			}
			continue
		}
		get := func(k string) string {
			if i, ok := col[k]; ok && i < len(f) {
				return strings.TrimSpace(f[i])
			}
			return ""
		}
		ws, ors := []string{get("W")}, []string{get("O")}
		if a := get("W_alt"); a != "" {
			ws = append(ws, a)
		}
		if a := get("O_alt"); a != "" {
			ors = append(ors, a)
		}
		for _, w := range ws {
			if !vocab.ValidWhere(w) {
				return fmt.Errorf("line %d: W %q is not an axis value", line+1, w)
			}
		}
		for _, o := range ors {
			if !decide.ValidOrigin(o) {
				return fmt.Errorf("line %d: O %q is not an axis value", line+1, o)
			}
		}
		set := func(pr bool) string {
			m := map[string]bool{}
			for _, w := range ws {
				for _, o := range ors {
					m[axisrules.Expected(decide.TierDefault, decide.Axes{Where: decide.Where(w), Origin: decide.Origin(o)}, pr)] = true
				}
			}
			var l []string
			for k := range m {
				l = append(l, k)
			}
			sort.Strings(l)
			return strings.Join(l, "|")
		}
		fmt.Fprintf(out, "%s\t%s\t%s\n", get("id"), set(true), set(false))
	}
	return sc.Err()
}
