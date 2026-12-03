package propose

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// TestBodyLanguages: the PR title / body / mitigation body in ja and en (golden), with no zh catalog text left.
func TestBodyLanguages(t *testing.T) {
	fix := contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"container": "worker", "limits.memory": "40Mi"}}
	v := &contract.VerifySpec{Source: "prometheus", Query: `sum(increase(kube_pod_container_status_restarts_total{namespace="$namespace",pod=~"$name-.*"}[3m])) or vector(0)`,
		Expect: "== 0", Within: "12m", Hold: "2m"}
	d := gitopsDiagnosis("resource_limit_misconfiguration", fix, v)
	d.Excludes = []string{"L1-scale-out", "memory_leak: usage is flat"}
	for _, l := range []i18n.Lang{i18n.JA, i18n.EN} {
		restore := i18n.Use(l)
		p, err := Build("inc-20261203-0001", gitopsSymptom(), d, nil, t0)
		if err != nil {
			restore()
			t.Fatal(err)
		}
		body := "# " + Title(p) + "\n\n" + Body(p, BodyInput{Symptom: gitopsSymptom(), Rejection: &Rejection{Found: true, Reason: "r", At: t0}})
		m, err := BuildMitigation("inc-1", gitopsSymptom(), leakWithMitigation(), mitigationDefaults, t0)
		if err != nil {
			restore()
			t.Fatal(err)
		}
		mit := "# " + Title(m) + "\n\n" + MitigationBody(m, BodyInput{Symptom: gitopsSymptom()})
		restore()
		golden(t, "body-gitops."+string(l)+".md", body)
		golden(t, "body-mitigation."+string(l)+".md", mit)
		for _, s := range []string{body, mit} {
			if leftover := zhLeft(s, l); leftover != "" {
				t.Errorf("%s output still has zh text %q:\n%s", l, leftover, s)
			}
		}
	}
}

// zhLeft: a zh catalog text (fixed part of at least 3 characters, not also part of the l text) that appears in s.
func zhLeft(s string, l i18n.Lang) string {
	for _, k := range []string{"pr.h.what", "pr.h.why", "pr.h.layer", "pr.h.verify", "pr.footer", "pr.what.symptom", "pr.what.target",
		"pr.cause", "pr.change", "pr.excluded", "pr.h.rejected", "mit.h.why", "mit.not-fix", "mit.h.verify", "mit.close", "mit.scope",
		"pr.layerwhy.L1", "exclude.L1-scale-out", "pr.by.ai.recheck", "pr.evidence.header"} {
		for _, part := range strings.Split(i18n.In(i18n.ZH, k), "%") {
			if part = strings.TrimSpace(part); len([]rune(part)) >= 3 && strings.Contains(s, part) && !strings.Contains(i18n.In(l, k), part) {
				return part
			}
		}
	}
	return ""
}
