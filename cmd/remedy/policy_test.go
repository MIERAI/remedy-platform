package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyShow(t *testing.T) {
	p := filepath.Join(t.TempDir(), "remedy.yaml")
	body := "mode: pr\nsources: {prometheus: {type: prometheus, url: 'http://x'}}\nrules: [r]\nlimits: {prs_per_repo_per_day: 5}\n" +
		"safety_policy: {version: remedy.policy/v1, max_attempts: 3}\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runPolicy(&out, []string{"show", "--config", p}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# effective safety policy, digest ", "version: remedy.policy/v1", "max_attempts: 3", "prs_per_repo_per_day: 5", "fixed:"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
	if err := runPolicy(&out, nil); err == nil {
		t.Fatal("no subcommand accepted")
	}
}
