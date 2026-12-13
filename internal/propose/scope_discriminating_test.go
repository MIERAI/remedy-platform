package propose

import (
	"reflect"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// verify.discriminating: a runtime_config proposal whose default is borrowed (crash_loop_bad_config: restarts == 0)
// is checked by the triggering alert's recovery; off, or a category with its own default, or a symptom that is not
// alert-born: as before.
func TestDefaultVerifyDiscriminating(t *testing.T) {
	crash := contract.VerifySpec{Source: "prometheus", Query: `sum(increase(kube_pod_container_status_restarts_total{namespace="$namespace",pod=~"$name-.*"}[3m]))`,
		Expect: "== 0", Within: "30m", Hold: "2m"}
	own := contract.VerifySpec{Source: "prometheus", Query: "own_check", Expect: "< 1", Within: "1h", Hold: "5m"}
	alert := contract.Symptom{Source: "prometheus-alerts", Labels: map[string]string{"alertname": "ErrorBudgetBurn", "namespace": "shop", "slo": "order-freshness"},
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "worker"}}
	plain := alert
	plain.Source = "rules"
	prop := func(cat, where string) *contract.Proposal {
		return &contract.Proposal{Category: cat, Where: where, Change: contract.FixSpec{Plugin: "gitops", Op: "revert-change"}}
	}
	run := func(p *contract.Proposal, s contract.Symptom, defaults map[string]contract.VerifySpec, on bool) *contract.VerifySpec {
		if err := DefaultVerifyOpts(p, s, defaults, on); err != nil {
			t.Fatal(err)
		}
		return p.Verify
	}
	borrowedOnly := map[string]contract.VerifySpec{"crash_loop_bad_config": crash}

	// off: the borrowed restart count, same as DefaultVerify
	off := run(prop("runtime_config_value", "runtime_config"), alert, borrowedOnly, false)
	p2 := prop("runtime_config_value", "runtime_config")
	if err := DefaultVerify(p2, alert, borrowedOnly); err != nil || !reflect.DeepEqual(off, p2.Verify) || !strings.Contains(off.Query, "restarts_total") {
		t.Fatalf("off: %+v / %+v", off, p2.Verify)
	}
	// on: the trigger's recovery, the borrowed source / within / hold
	for _, p := range []*contract.Proposal{prop("runtime_config_value", "runtime_config"), prop("config_regression", "runtime_config"), prop("runtime_config_value", "")} {
		v := run(p, alert, borrowedOnly, true)
		if v == nil || !strings.HasPrefix(v.Query, `max(ALERTS{alertname="ErrorBudgetBurn"`) || v.Expect != "== 0" || v.Within != "30m" || v.Hold != "2m" || v.Source != "prometheus" {
			t.Errorf("%s/%s on: %+v", p.Category, p.Where, v)
		}
	}
	// on, but the category has its own default: it wins
	if v := run(prop("runtime_config_value", "runtime_config"), alert, map[string]contract.VerifySpec{"crash_loop_bad_config": crash, "runtime_config_value": own}, true); v.Query != "own_check" {
		t.Errorf("own default: %+v", v)
	}
	// on, not alert-born: the borrowed default
	if v := run(prop("runtime_config_value", "runtime_config"), plain, borrowedOnly, true); !strings.Contains(v.Query, "restarts_total") {
		t.Errorf("not alert-born: %+v", v)
	}
	// on, another where (startup config crashes: the restart count tells): unchanged
	if v := run(prop("crash_loop_bad_config", "startup_config"), alert, borrowedOnly, true); !strings.Contains(v.Query, "restarts_total") {
		t.Errorf("startup config: %+v", v)
	}
	// on, no default at all: still none
	if v := run(prop("runtime_config_value", "runtime_config"), alert, nil, true); v != nil {
		t.Errorf("no default: %+v", v)
	}
}
