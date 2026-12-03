package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// TestReportLanguages: the incident report in ja and en (golden files; go test -run TestReportLanguages -update-i18n
// rewrites them) carries none of the zh report text.
func TestReportLanguages(t *testing.T) {
	at := time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC)
	v := 137.0
	inc := port.Incident{ID: "inc-20261203-abcdef", CreatedAt: at,
		Symptom: contract.Symptom{ID: "s1", Kind: "crash-loop", Source: "prometheus", Fingerprint: "fp", StartsAt: at,
			Summary: "KubePodCrashLooping firing on storefront-zoo/worker",
			Target:  contract.Target{Kind: "k8s-workload", Namespace: "storefront-zoo", Name: "worker"},
			Labels:  map[string]string{"alertname": "KubePodCrashLooping"}},
		Diagnosis: &contract.Diagnosis{By: "ai", Model: "m",
			Hypotheses: []contract.Hypothesis{{Statement: "limit too low", Accepted: true, Claims: []contract.Claim{
				{Evidence: contract.Evidence{Query: "q1", Value: &v}, Expect: "== 137", Rechecked: true, Holds: true}}},
				{Statement: "leak", Claims: []contract.Claim{{Evidence: contract.Evidence{Query: "q2"}, Expect: "> 0", Note: "empty"}}}},
			Conclusion: &contract.Conclusion{Cause: "limit too low", Category: "resource_limit_misconfiguration", Layer: contract.L1Config, Confidence: 0.9},
			Fix:        &contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "40Mi"}},
			Mitigation: &contract.Mitigation{Fix: contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "40Mi"}}, Why: "w"},
			Excludes:   []string{"a", "b"},
			Verify:     &contract.VerifySpec{Query: "q3", Expect: "== 0", Within: "12m", Hold: "2m"},
			Reason:     "gate"}}
	for _, l := range []i18n.Lang{i18n.JA, i18n.EN} {
		restore := i18n.Use(l)
		md := RenderReport(inc, nil)
		restore()
		p := filepath.Join("testdata", "report."+string(l)+".md")
		if os.Getenv("UPDATE_I18N") != "" {
			_ = os.MkdirAll("testdata", 0o755)
			_ = os.WriteFile(p, []byte(md), 0o644)
		}
		want, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("%v (UPDATE_I18N=1 go test -run TestReportLanguages)", err)
		}
		if string(want) != md {
			t.Errorf("%s mismatch:\n%s", p, md)
		}
		for _, k := range []string{"rep.h.symptom", "rep.h.conclusion", "rep.h.evidence", "rep.h.would", "rep.h.why-report", "rep.label", "rep.mit.step1", "rep.step2", "rep.would.fix", "rep.confidence"} {
			zh := strings.TrimSpace(i18n.In(i18n.ZH, k))
			if strings.Contains(md, zh) && !strings.Contains(i18n.In(l, k), zh) {
				t.Errorf("%s report still has %q", l, zh)
			}
		}
	}
}
