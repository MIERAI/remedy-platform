package rule

import (
	"errors"
	"fmt"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// VerifyErrors: the problems of a verify spec template (required fields, expect syntax, template
// variables, within > hold + query window). Shared by rule compilation and the per-category default
// verify specs of the user config.
func VerifyErrors(v contract.VerifySpec) []error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if v.Source == "" || v.Query == "" || v.Expect == "" || v.Within == "" {
		bad("verify: source, query, expect and within are required")
	}
	if v.Expect != "" && !expectRe.MatchString(v.Expect) {
		bad("verify: expect %q: want '<op> <value>' with op one of < <= > >= == !=", v.Expect)
	}
	for _, s := range []string{v.Query, v.Expect, v.Within, v.Hold} {
		if err := CheckTemplate(s); err != nil {
			bad("verify: %v", err)
		}
	}
	if err := checkVerifyWindows(v); err != nil {
		bad("verify: %v", err)
	}
	if c := v.Cause; c != nil {
		if c.Source == "" || c.Query == "" || c.Expect == "" {
			bad("verify.cause: source, query and expect are required")
		}
		if c.Expect != "" && !expectRe.MatchString(c.Expect) {
			bad("verify.cause: expect %q: want '<op> <value>'", c.Expect)
		}
		for _, s := range []string{c.Query, c.Expect} {
			if err := CheckTemplate(s); err != nil {
				bad("verify.cause: %v", err)
			}
		}
	}
	return errs
}

// CheckVerify: VerifyErrors joined (nil = fine).
func CheckVerify(v contract.VerifySpec) error { return errors.Join(VerifyErrors(v)...) }

// RenderVerify expands a verify spec template for one symptom (queries with ExpandQuery: label values
// cannot break out of a matcher). The cause check is expanded too. The input is not modified.
func (v Vars) RenderVerify(s contract.VerifySpec) (contract.VerifySpec, error) {
	out := s
	var e [4]error
	out.Query, e[0] = v.ExpandQuery(s.Query)
	out.Expect, e[1] = v.Expand(s.Expect)
	out.Within, e[2] = v.Expand(s.Within)
	out.Hold, e[3] = v.Expand(s.Hold)
	errs := e[:]
	if s.Cause != nil {
		c := *s.Cause
		var c1, c2 error
		c.Query, c1 = v.ExpandQuery(s.Cause.Query)
		c.Expect, c2 = v.Expand(s.Cause.Expect)
		if err := errors.Join(c1, c2); err != nil {
			errs = append(errs, fmt.Errorf("cause: %w", err))
		}
		out.Cause = &c
	}
	return out, errors.Join(errs...)
}
