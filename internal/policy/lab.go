package policy

import "fmt"

// Lab: the one rule for every lab-only switch (action_policy.tier lab, gate.lab_bypass, verify.hold / within): a
// throwaway environment (lab: true) that sees synthetic data only (data_class: synthetic) and, for a switch that lets
// changes through (needMode), runs in PR mode. what names the switch in the error. Not a parameter of the policy: a
// configuration cannot loosen it. Not the kernel (checked at load).
func Lab(what string, lab bool, dataClass, mode string, needMode bool) error {
	var missing []string
	if !lab {
		missing = append(missing, "lab: true")
	}
	if dataClass != "synthetic" {
		missing = append(missing, fmt.Sprintf("data_class: synthetic (it is %s)", dataClass))
	}
	if needMode && mode != "pr" {
		missing = append(missing, fmt.Sprintf("mode: pr (it is %q)", mode))
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s is for lab environments with synthetic data only: it also needs %v (never on a real system)", what, missing)
	}
	return nil
}
