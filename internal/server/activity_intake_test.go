package server

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/context/activity"
)

func TestActivityIntakeConfig(t *testing.T) {
	c, err := LoadConfig(writeConfig(t, `
activity:
  source: prometheus
  intake:
    - {inflow: jobs_created_total, outflow: jobs_processed_total, select: 'app="web"'}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Activity.Intake; len(got) != 1 || got[0].Inflow != "jobs_created_total" || got[0].Outflow != "jobs_processed_total" || got[0].Select != `app="web"` {
		t.Fatalf("%+v", got)
	}
	for name, body := range map[string]string{
		"inflow":  `{inflow: "bad name", outflow: o_total}`,
		"outflow": `{inflow: i_total}`,
		"select":  `{inflow: i_total, outflow: o_total, select: 'app="a"} or up{'}`,
	} {
		_, err := LoadConfig(writeConfig(t, "activity: {source: prometheus, intake: ["+body+"]}\n"))
		if err == nil || !strings.Contains(err.Error(), "intake") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// The zoo's configuration templates declare the intake / processing pair of the zoo's application (the core code
// knows no application names): both templates must carry it and the pair must be valid.
func TestZooTemplatesDeclareIntakePair(t *testing.T) {
	for _, f := range []string{"../../e2e/zoo/remedy.zoo.yaml", "../../e2e/zoo/remedy.zoo.escalate.yaml"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var c struct {
			Activity *ActivityConfig `yaml:"activity"`
		}
		if err := yaml.Unmarshal(b, &c); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if c.Activity == nil || len(c.Activity.Intake) != 1 {
			t.Fatalf("%s: no intake pair", f)
		}
		ip := c.Activity.Intake[0]
		if ip.Inflow != "orders_created_total" || ip.Outflow != "orders_processed_total" {
			t.Errorf("%s: pair %+v", f, ip)
		}
		if err := (activity.IntakePair{Inflow: ip.Inflow, Outflow: ip.Outflow, Select: ip.Select}).Valid(); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}
