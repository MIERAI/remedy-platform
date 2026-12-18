package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// A set's answer key (*.tsv) ships with its scenarios (2026-12-18: merger-key.tsv was left behind).
func TestTarGzShipsTSV(t *testing.T) {
	d := t.TempDir()
	for _, n := range []string{"a.yaml", "merger-key.tsv", "notes.md"} {
		if err := os.WriteFile(filepath.Join(d, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	enc, err := tarGz(d)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(enc), ""))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	var got []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, h.Name)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "a.yaml,merger-key.tsv" {
		t.Fatalf("shipped %v, want a.yaml and merger-key.tsv only", got)
	}
}
