package rule

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestVerifyErrors(t *testing.T) {
	ok := contract.VerifySpec{Source: "prometheus", Query: `sum(increase(r{namespace="$namespace"}[1h]))`, Expect: "== 0", Within: "3d", Hold: "6h"}
	if err := CheckVerify(ok); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		mut  func(v *contract.VerifySpec)
		want string
	}{
		{func(v *contract.VerifySpec) { v.Within = "7h" }, "within 7h must be longer"},
		{func(v *contract.VerifySpec) { v.Source = "" }, "required"},
		{func(v *contract.VerifySpec) { v.Expect = "zero" }, "expect"},
		{func(v *contract.VerifySpec) { v.Query = `r{ns="$nmspace"}` }, "unknown template variable $nmspace"},
		{func(v *contract.VerifySpec) {
			v.Cause = &contract.VerifyCheck{Source: "prometheus", Query: "deriv(h[3d])", Expect: "< 1"}
		}, "query window"},
		{func(v *contract.VerifySpec) {
			v.Cause = &contract.VerifyCheck{Source: "prometheus", Query: "x", Expect: "< $nope"}
		}, "verify.cause"},
	}
	for i, tc := range cases {
		v := ok
		tc.mut(&v)
		if err := CheckVerify(v); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%d: err = %v, want %q", i, err, tc.want)
		}
	}
}

func TestRenderVerifyExpandsCause(t *testing.T) {
	s := contract.Symptom{Target: contract.Target{Namespace: "shop-prod", Name: "api"}}
	in := contract.VerifySpec{Source: "p", Query: `r{namespace="$namespace"}`, Expect: "== 0", Within: "3d",
		Cause: &contract.VerifyCheck{Source: "p", Query: `deriv(w{pod=~"$name-.*"}[6h])`, Expect: "< 1000"}}
	out, err := NewVars(s).RenderVerify(in)
	if err != nil || out.Query != `r{namespace="shop-prod"}` || out.Cause.Query != `deriv(w{pod=~"api-.*"}[6h])` {
		t.Fatalf("%+v %+v %v", out, out.Cause, err)
	}
	if in.Cause.Query != `deriv(w{pod=~"$name-.*"}[6h])` {
		t.Fatal("input modified")
	}
	s.Target.Name = `x"}`
	if _, err := NewVars(s).RenderVerify(in); err == nil {
		t.Fatal("unsafe value accepted in a cause query")
	}
}
