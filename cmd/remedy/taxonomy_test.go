package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestTaxonomyExpect(t *testing.T) {
	in := "set\tid\tW\tO\tW_alt\tO_alt\n" +
		"v2\ta\truntime_config\tgitops_change\t\t\n" +
		"v2\tb\tresources\tno_change\t\t\n" +
		"v4\tc\tdb_internal\tout_of_band\t\tunknown\n" +
		"v4\td\tresources\tgitops_change\tscheduling\t\n"
	var out bytes.Buffer
	if err := runTaxonomy(strings.NewReader(in), &out, []string{"expect"}); err != nil {
		t.Fatal(err)
	}
	want := "id\texpected_pr\texpected_suggest\n" +
		"a\tpr\tpr\n" +
		"b\tpr\treport-only\n" +
		"c\treport-only\treport-only\n" +
		"d\tpr\tpr\n"
	if out.String() != want {
		t.Errorf("got\n%s", out.String())
	}
	out.Reset()
	if err := runTaxonomy(nil, &out, []string{"names"}); err != nil || !strings.Contains(out.String(), "config_regression\tbad_deployment\n") {
		t.Errorf("names: %v %q", err, out.String())
	}
	out.Reset()
	if err := runTaxonomy(nil, &out, []string{"legacy"}); err != nil || !strings.Contains(out.String(), "config_regression\tstartup_config\tcrash_loop_bad_config\n") ||
		strings.Contains(out.String(), "config_regression\tcode\t") || strings.Contains(out.String(), "runtime_config_value\t") {
		t.Errorf("legacy: %v %q", err, out.String())
	}
	out.Reset()
	if err := runTaxonomy(nil, &out, []string{"axes"}); err != nil || !strings.Contains(out.String(), "bad_deployment\tcode\tgitops_change\n") {
		t.Errorf("axes: %v %q", err, out.String())
	}
	if err := runTaxonomy(strings.NewReader("id\tW\tO\nx\tbogus\tunknown\n"), &out, []string{"expect"}); err == nil {
		t.Error("accepted a bad W")
	}
}

// -vocab v0.2 accepts the place admission (report-only); without it admission is not an axis value.
func TestTaxonomyExpectVocab(t *testing.T) {
	in := "id\tW\tO\nS1\tadmission\tout_of_band\n"
	var out strings.Builder
	if err := runTaxonomy(strings.NewReader(in), &out, []string{"expect"}); err == nil {
		t.Error("admission accepted without -vocab")
	}
	out.Reset()
	if err := runTaxonomy(strings.NewReader(in), &out, []string{"expect", "-vocab", "v0.2"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "S1\treport-only\treport-only\n") {
		t.Errorf("%q", out.String())
	}
}

// -vocab v0.3 accepts node_component (report-only); -vocab v0.2 and no -vocab do not.
func TestTaxonomyExpectVocabV03(t *testing.T) {
	in := "id\tW\tO\nS1\tnode_component\tunknown\n"
	var out strings.Builder
	for _, args := range [][]string{{"expect"}, {"expect", "-vocab", "v0.2"}} {
		if err := runTaxonomy(strings.NewReader(in), &out, args); err == nil {
			t.Errorf("%v: node_component accepted", args)
		}
	}
	out.Reset()
	for _, v := range []string{"v0.3", "v0.4"} {
		out.Reset()
		if err := runTaxonomy(strings.NewReader(in+"S2\tadmission\tout_of_band\n"), &out, []string{"expect", "-vocab", v}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "S1\treport-only\treport-only\n") || !strings.Contains(out.String(), "S2\treport-only\treport-only\n") {
			t.Errorf("%s: %q", v, out.String())
		}
	}
}
