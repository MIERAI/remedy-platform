package ai

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

type constSource struct {
	name string
	v    float64
}

func (c constSource) Name() string { return c.name }
func (c constSource) Query(context.Context, port.Query) (port.Result, error) {
	v := c.v
	return port.Result{Value: &v, Text: "FATAL: password authentication failed"}, nil
}

// design §6.17: log claims from the live log source alone never accept a hypothesis; with a metric claim they do.
func TestLogClaimsAloneAreNotEnough(t *testing.T) {
	conclude := func(claims string) string {
		return `{"action":"conclude","hypotheses":[{"statement":"credentials wrong","claims":[` + claims + `]}],
		 "conclusion":{"hypothesis":0,"cause":"wrong password","category":"crash_loop_bad_config","confidence":0.7},"fix":null}`
	}
	logClaim := `{"source":"logs","expr":"logs:shop/web:grep:(?i)authentication failed","expect":">= 1"}`
	srcs := SourceMap{"logs": constSource{"logs", 3}, "prom": constSource{"prom", 5}}
	s := contract.Symptom{ID: "s", StartsAt: time.Now()}
	d := &Diagnoser{Model: scripted(conclude(logClaim), conclude(logClaim), conclude(logClaim)), Sources: srcs, Allowed: []string{"prom", "logs"}}
	r, _ := d.Run(context.Background(), s)
	if r.Diagnosis.Conclusion != nil || !strings.Contains(r.Diagnosis.Reason, "log text only") {
		t.Fatalf("accepted on logs alone: %+v %s", r.Diagnosis.Conclusion, r.Diagnosis.Reason)
	}
	d.Model = scripted(conclude(logClaim + `,{"source":"prom","expr":"increase(kube_pod_container_status_restarts_total[15m])","expect":">= 1"}`))
	if r, _ = d.Run(context.Background(), s); r.Diagnosis.Conclusion == nil {
		t.Fatalf("not accepted with a metric claim: %s", r.Diagnosis.Reason)
	}
}
