package ai

import (
	"reflect"
	"sort"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/policy"
)

// The model's vocabulary and the kernel's safety gate read one op table: the fields a human must fill and the
// mitigation-only ops are the same in both.
func TestFixOpsMatchPolicyOps(t *testing.T) {
	var mitOnly []string
	for plugin, ops := range FixOps {
		for op, spec := range ops {
			name := plugin + "/" + op
			if spec.mitigationOnly {
				mitOnly = append(mitOnly, name)
			}
			if want := policy.DefaultOps.NeedsHuman[name]; !reflect.DeepEqual(spec.needHuman, want) {
				t.Errorf("%s: needHuman %v, policy %v", name, spec.needHuman, want)
			}
		}
	}
	want := append([]string(nil), policy.DefaultOps.MitigationOnly...)
	sort.Strings(mitOnly)
	sort.Strings(want)
	if !reflect.DeepEqual(mitOnly, want) {
		t.Errorf("mitigation-only: model %v, policy %v", mitOnly, want)
	}
}
