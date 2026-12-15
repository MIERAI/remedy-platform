package arch

import (
	"reflect"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// The platform never merges (design §9, a safety rule without a parameter): the forge port the loop and the proposer
// use has no way to. A human merges; `remedy pr merge` is the human's command on its own forge type.
func TestForgePortHasNoMerge(t *testing.T) {
	ft := reflect.TypeOf((*port.Forge)(nil)).Elem()
	for i := range ft.NumMethod() {
		if name := strings.ToLower(ft.Method(i).Name); strings.Contains(name, "merge") || strings.Contains(name, "approve") {
			t.Errorf("port.Forge has %s: the platform must not be able to merge", ft.Method(i).Name)
		}
	}
}
