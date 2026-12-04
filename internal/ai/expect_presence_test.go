package ai

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/port"
)

func TestExpectPresence(t *testing.T) {
	v := 1.0
	empty, some, text := port.Result{}, port.Result{Value: &v, Series: 1}, port.Result{Text: "x"}
	for _, c := range []struct {
		e    string
		r    port.Result
		want bool
	}{
		{"empty", empty, true}, {"empty", some, false}, {"empty", text, false},
		{"(empty)", empty, true}, {`"(empty)"`, empty, true}, {"== (empty)", empty, true}, {"absent", some, false},
		{"present", some, true}, {"present", empty, false}, {"!empty", text, true}, {"exists", empty, false},
	} {
		got, err := EvalExpect(c.e, c.r)
		if err != nil || got != c.want {
			t.Errorf("%q on %+v: %v %v", c.e, c.r, got, err)
		}
	}
	// numeric expectations on an empty result still do not hold
	if ok, _ := EvalExpect("== 0", empty); ok {
		t.Error("== 0 held on an empty result")
	}
}
