package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestSwitchesCommand(t *testing.T) {
	var out bytes.Buffer
	if err := runSwitches(&out, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# switches: ", "## default (", "## option (", "## unverified (", "expires 2027-01-31"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
	if err := runSwitches(&out, []string{"x"}); err == nil {
		t.Fatal("argument accepted")
	}
}
