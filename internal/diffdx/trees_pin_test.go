package diffdx

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"testing"
)

// treesHash: the frozen built-in tree set (the set the dev and exam measurements were taken on), over the trees' bodies:
// each file without its knowledge/v1 envelope (the top-level `knowledge:` block), so status / history edits do not
// touch it. Same value as `shasum -a 256 *.yaml | shasum -a 256` inside trees/ on the files with the envelope block
// removed. Changing a tree's body changes this hash: re-measure, then update it in the same change, with the new numbers
// in the PR.
const treesHash = "8d38432f2cadfeb6c0fa85d50154cd9a30e39592a92cd804e986b27a799c4bcd"

func TestBuiltinTreesPinned(t *testing.T) {
	names, err := fs.Glob(builtin, "trees/*.yaml")
	if err != nil || len(names) == 0 {
		t.Fatalf("trees: %v %v", names, err)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		raw, err := fs.ReadFile(builtin, n)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "%x  %s\n", sha256.Sum256(treeBody(raw)), strings.TrimPrefix(n, "trees/"))
	}
	sum := sha256.Sum256([]byte(b.String()))
	if got := hex.EncodeToString(sum[:]); got != treesHash {
		t.Fatalf("built-in trees changed: hash %s, pinned %s (re-measure before re-pinning)", got, treesHash)
	}
}

// treeBody: a tree file without its envelope — the line `knowledge:` at the start of a line and the indented lines that
// follow it.
func treeBody(raw []byte) []byte {
	var out []byte
	in := false
	for _, line := range strings.SplitAfter(string(raw), "\n") {
		switch {
		case strings.HasPrefix(line, "knowledge:"):
			in = true
			continue
		case in && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")):
			continue
		}
		in = false
		out = append(out, line...)
	}
	return out
}

// The envelope is outside the pinned body; the body is everything else, byte for byte.
func TestTreeBody(t *testing.T) {
	body := "# c\nversion: 1\ntree: x\n"
	with := "# c\nknowledge:\n  schema: knowledge/v1\n  id: diffdx:x\nversion: 1\ntree: x\n"
	if got := string(treeBody([]byte(with))); got != body {
		t.Fatalf("%q", got)
	}
	if got := string(treeBody([]byte(body))); got != body {
		t.Fatalf("no envelope: %q", got)
	}
}
