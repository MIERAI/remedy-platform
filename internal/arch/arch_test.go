package arch

import (
	"bufio"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// root: the repository root (this package is internal/arch).
const root = "../.."

// kernelFiles: the kernel's non-test files, by package dir.
func kernelFiles(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, k := range Kernel {
		if k.Files != nil {
			for _, f := range k.Files {
				if _, err := os.Stat(filepath.Join(root, k.Dir, f)); err != nil {
					t.Fatalf("kernel file %s/%s: %v", k.Dir, f, err)
				}
				out[k.Dir] = append(out[k.Dir], f)
			}
			continue
		}
		ents, err := os.ReadDir(filepath.Join(root, k.Dir))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			n := e.Name()
			if !e.IsDir() && strings.HasSuffix(n, ".go") && !strings.HasSuffix(n, "_test.go") {
				out[k.Dir] = append(out[k.Dir], n)
			}
		}
	}
	return out
}

func countLines(t *testing.T, p string) int {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		n++
	}
	return n
}

// TestKernelSize: the kernel's non-test lines per package and in all (`go test ./internal/arch -run KernelSize -v`
// prints them). Over KernelLimit it fails (architecture v2 step A6: the architecture checks run in CI, 2026-12-17).
func TestKernelSize(t *testing.T) {
	files := kernelFiles(t)
	dirs := make([]string, 0, len(files))
	for d := range files {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	total := 0
	for _, d := range dirs {
		n := 0
		for _, f := range files[d] {
			n += countLines(t, filepath.Join(root, d, f))
		}
		total += n
		t.Logf("%-20s %5d", d, n)
	}
	t.Logf("%-20s %5d (limit %d)", "kernel", total, KernelLimit)
	if total > KernelLimit {
		t.Errorf("the kernel is %d lines, over the limit of %d (architecture v2 §11): move code out to a plugin, or raise KernelLimit with the user's decision", total, KernelLimit)
	}
}

// isPlugin: the import path is a plugin package or under one.
func isPlugin(path string) (string, bool) {
	for _, p := range Plugins {
		full := Module + "/" + p
		if path == full || strings.HasPrefix(path, full+"/") {
			return p, true
		}
	}
	return "", false
}

// TestKernelImports: no kernel file imports a plugin package, except the known debt (which may only shrink); the
// decision package never imports the model package, debt or not.
func TestKernelImports(t *testing.T) {
	seen := map[string]bool{}
	for d, fs := range kernelFiles(t) {
		for _, f := range fs {
			af, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, d, f), nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, im := range af.Imports {
				path, _ := strconv.Unquote(im.Path.Value)
				if d == "internal/decide" && (path == Module+"/internal/ai" || strings.HasPrefix(path, Module+"/internal/ai/")) {
					t.Errorf("%s/%s imports %s: the decision must not depend on model calls", d, f, path)
					continue
				}
				if _, ok := isPlugin(path); !ok {
					continue
				}
				key := d + "/" + f + " → " + strings.TrimPrefix(path, Module+"/")
				if _, debt := KnownDebt[key]; debt {
					seen[key] = true
					continue
				}
				t.Errorf("kernel file %s/%s imports plugin package %s", d, f, path)
			}
		}
	}
	for k := range KnownDebt {
		if !seen[k] {
			t.Errorf("known debt %q is gone: remove it from KnownDebt", k)
		}
	}
}

// TestKernelDefinition: the kernel and plugin lists name directories that exist and do not overlap.
func TestKernelDefinition(t *testing.T) {
	for _, k := range Kernel {
		if _, err := os.Stat(filepath.Join(root, k.Dir)); err != nil {
			t.Errorf("kernel %s: %v", k.Dir, err)
		}
		if _, ok := isPlugin(Module + "/" + k.Dir); ok {
			t.Errorf("%s is both kernel and plugin", k.Dir)
		}
	}
	for _, p := range Plugins {
		if _, err := os.Stat(filepath.Join(root, p)); err != nil {
			t.Errorf("plugin %s: %v", p, err)
		}
	}
}
