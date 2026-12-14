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

// treesHash: the frozen built-in tree set (the set the dev and exam measurements were taken on). Same value as
// `shasum -a 256 *.yaml | shasum -a 256` inside trees/. Changing a tree changes this hash: re-measure, then update it
// in the same change, with the new numbers in the PR.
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
		fmt.Fprintf(&b, "%x  %s\n", sha256.Sum256(raw), strings.TrimPrefix(n, "trees/"))
	}
	sum := sha256.Sum256([]byte(b.String()))
	if got := hex.EncodeToString(sum[:]); got != treesHash {
		t.Fatalf("built-in trees changed: hash %s, pinned %s (re-measure before re-pinning)", got, treesHash)
	}
}
