package rule

import (
	"strings"
	"testing"
)

const withMitigation = sample + `mitigation:
  fix: { plugin: gitops, op: rollback, fields: { container: api, to: $label_tag_from } }
  why: "上线 $label_tag_from 之后"
  verify: { source: prometheus, query: 'up{namespace="$namespace"}', expect: '== 1', within: 2h, hold: 15m }
`

func TestMitigationRendered(t *testing.T) {
	c := mustParse(t, withMitigation)
	s := symptom()
	s.Target.Labels["tag_from"] = "abc1234"
	r, err := c.Render(s)
	if err != nil {
		t.Fatal(err)
	}
	m := r.Mitigation
	if m == nil || m.Fix.Fields["to"] != "abc1234" || m.Why != "上线 abc1234 之后" || m.Verify == nil || !m.Verify.Mitigation || m.Verify.Query != `up{namespace="ns"}` {
		t.Fatalf("%+v", m)
	}
	delete(s.Target.Labels, "tag_from")
	if _, err := c.Render(s); err == nil || !strings.Contains(err.Error(), "mitigation.fix") {
		t.Fatalf("missing label: %v", err)
	}
}

func TestMitigationValidation(t *testing.T) {
	for name, tc := range map[string]struct{ from, to, want string }{
		"not a mitigation op": {"op: rollback", "op: set-probe", "not a mitigation op"},
		"no plugin":           {"plugin: gitops, op: rollback", "op: rollback", "plugin and op are required"},
		"verify window":       {"within: 2h, hold: 15m", "within: 10m, hold: 15m", "mitigation.verify"},
		"bad template":        {"上线 $label_tag_from", "上线 $tag", "mitigation.why"},
	} {
		t.Run(name, func(t *testing.T) {
			y := strings.Replace(withMitigation, tc.from, tc.to, 1)
			if y == withMitigation {
				t.Fatal("replacement did not apply")
			}
			if _, err := Parse([]byte(y), "t.yaml"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
	// an L0 rule (external cause) takes no mitigation
	y := strings.Replace(withMitigation, "layer: L2", "layer: L0", 1)
	y = strings.Replace(y, y[strings.Index(y, "fix:\n  plugin: api-factory"):strings.Index(y, "verify: { source: prometheus, query: 'p99")], "", 1)
	if _, err := Parse([]byte(y), "t.yaml"); err == nil || !strings.Contains(err.Error(), "L0 (external cause) takes no mitigation") {
		t.Fatalf("L0: %v", err)
	}
}
