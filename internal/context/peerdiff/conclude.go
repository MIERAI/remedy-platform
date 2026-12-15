package peerdiff

import (
	"regexp"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// RuleID: the diagnosis' rule (By rule: a deterministic conclusion, like the rule engine's).
const RuleID = "peer-diff"

// Verdict: what the stage concludes. Confidence is the stage's own (1 = a clean split on one object, backed by the
// repository; lower = report-only); the diagnosis keeps the rule engine's convention (no confidence).
type Verdict struct {
	Diagnosis  contract.Diagnosis
	Confidence float64
	Reasons    []string
}

var (
	kindNameRe  = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{0,62}/[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
	alertnameRe = regexp.MustCompile(`^[A-Za-z_:][A-Za-z0-9_:]{0,127}$`)
)

// Conclude: the deterministic stage (run only when no rule matched and no model is configured). Labels of the Provider in → a conclusion, or false (abstain: no decisive
// difference, or one the platform cannot act on; the document stays evidence for whoever diagnoses next).
//
//   - resync: one object differs between unhealthy and healthy pods, the repository declares the healthy side, the
//     object is a workload / ConfigMap / Secret → config_drift (L1), gitops resync of that object, verified like the
//     drift rule (the triggering alert stops). After a ConfigMap / Secret resync the pods that already read the
//     changed value keep it until they restart (a crash-looping container restarts by itself).
//   - report: the unhealthy pods are all on one node, nothing else differs, and something corroborates it → the
//     node is the suspect (place node_component under vocabulary v0.3), L0, report-only: a human drains / repairs it.
func Conclude(s contract.Symptom, v decide.Vocab) (Verdict, bool) {
	l := s.Target.Labels
	if l[LabelResult] != "decisive" || !kindNameRe.MatchString(l[LabelObject]) {
		return Verdict{}, false
	}
	kind, name, _ := strings.Cut(l[LabelObject], "/")
	facts := axisrules.FactsOfTarget(s.Target.Name, l)
	claim := contract.Claim{
		Evidence: contract.Evidence{Name: "peer_diff", Source: "literal", Query: LabelResult + "," + LabelKind + "," + LabelObject + "," + LabelDeclared,
			Text: l[LabelKind] + " " + l[LabelObject] + " (unhealthy " + l[LabelBad] + ", healthy " + l[LabelGood] + ", declared " + nonEmpty(l[LabelDeclared], "unknown") + ")"},
		Expect: "decisive", Rechecked: true, Holds: true,
	}
	d := contract.Diagnosis{
		Schema:  contract.SchemaDiagnosis,
		ID:      s.ID + "/rule/" + RuleID,
		Symptom: s.ID,
		By:      "rule",
		Rule:    RuleID,
		Target:  &contract.Target{Kind: kind, Name: name, Namespace: s.Target.Namespace},
	}
	var vd Verdict
	switch l[LabelAction] {
	case "resync":
		cause := i18n.T("pd.cause-resync", l[LabelObject], l[LabelKind], l[LabelBad], l[LabelGood])
		res := axisrules.ResolveFullIn(v, "config_drift", l[LabelWhere], "", facts)
		d.Conclusion = &contract.Conclusion{Cause: cause, Category: "config_drift", Layer: contract.L1Config,
			Where: string(res.Where), Origin: string(res.Origin), OriginSource: res.Source}
		d.Fix = &contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"kind": kind, "name": name}}
		d.Reason = i18n.T("pd.reason-resync", l[LabelObject])
		if kind == "ConfigMap" || kind == "Secret" {
			d.Reason += "; " + i18n.T("pd.reason-restart", l[LabelObject])
		}
		vd.Confidence = 1
	case "report":
		cause := i18n.T("pd.cause-node", name, l[LabelBad], strings.ReplaceAll(l[LabelNodeWhy], "+", ", "))
		res := axisrules.ResolveFullIn(v, "unknown", l[LabelWhere], "", facts)
		d.Conclusion = &contract.Conclusion{Cause: cause, Category: "unknown", Layer: contract.L0NoFix,
			Where: string(res.Where), Origin: string(res.Origin), OriginSource: res.Source}
		d.ReportOnly = true
		d.Reason = i18n.T("pd.reason-node", name)
		d.Target = &contract.Target{Kind: "Node", Name: name}
		vd.Confidence = 0.6
	default:
		return Verdict{}, false
	}
	if v.On() {
		ns := s.Target.Namespace
		if kind == "Node" {
			ns = "-"
		}
		d.Conclusion.CulpritObject = kind + "/" + ns + "/" + name
	}
	d.Hypotheses = []contract.Hypothesis{{Statement: d.Conclusion.Cause, Claims: []contract.Claim{claim}, Accepted: true}}
	if an := alertname(s); an != "" && d.Fix != nil && dnsRe.MatchString(s.Target.Namespace) {
		q := `max(ALERTS{alertname="` + an + `",alertstate="firing",namespace="` + s.Target.Namespace + `"}) or vector(0)`
		d.Verify = &contract.VerifySpec{Source: "prometheus", Query: q, Expect: "== 0", Within: "2h", Hold: "10m"}
	}
	vd.Diagnosis = d
	vd.Reasons = []string{claim.Evidence.Text, d.Reason}
	return vd, true
}

// alertname: the triggering alert (target label, else symptom label), when it is a plain metric name.
func alertname(s contract.Symptom) string {
	a := s.Target.Labels["alertname"]
	if a == "" {
		a = s.Labels["alertname"]
	}
	if !alertnameRe.MatchString(a) {
		return ""
	}
	return a
}

// Stage: Conclude as one of the rule engine's model-free stages (a diagnose.FuncStage of the diagnosis pipeline: when no rule
// matched and no model is configured); an abstention carries only its reason (AbstainReason).
func Stage(v decide.Vocab) func(contract.Symptom) (contract.Diagnosis, bool) {
	return func(s contract.Symptom) (contract.Diagnosis, bool) {
		vd, ok := Conclude(s, v)
		if !ok {
			return contract.Diagnosis{Reason: AbstainReason(s)}, false
		}
		vd.Diagnosis.At = time.Now()
		return vd.Diagnosis, true
	}
}

// AbstainReason: why Conclude abstains on s, from the Provider's labels (no comparison, no unhealthy pod, no healthy
// peer, no decisive difference, or a decisive one the platform cannot act on).
func AbstainReason(s contract.Symptom) string {
	l := s.Target.Labels
	switch r := l[LabelResult]; r {
	case "":
		return i18n.T("pd.abstain-no-labels")
	case "no_bad":
		return i18n.T("pd.abstain-no-bad")
	case "no_peer":
		return i18n.T("pd.abstain-no-peer")
	case "none":
		return i18n.T("pd.abstain-none")
	case "suspects":
		return i18n.T("pd.abstain-suspects", nonEmpty(l[LabelSuspects], "?"))
	case "decisive":
		if !kindNameRe.MatchString(l[LabelObject]) {
			return i18n.T("pd.abstain-no-object", l[LabelKind])
		}
		if l[LabelDeclared] != "good" {
			return i18n.T("pd.abstain-not-declared", l[LabelKind], l[LabelObject], nonEmpty(l[LabelDeclared], "unknown"))
		}
		return i18n.T("pd.abstain-not-resyncable", l[LabelKind], l[LabelObject])
	default:
		return i18n.T("pd.abstain-other", r)
	}
}
