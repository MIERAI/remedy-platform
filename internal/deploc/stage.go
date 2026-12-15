package deploc

import (
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// RuleID: the diagnosis's rule id (diagnosis.rule; the record of how a model-free conclusion came about).
const RuleID = "dep-localization"

// Stage: the conclusion from the Provider's labels (facts in → a conclusion with reasons, or abstain). Built from the
// same block; the diagnosis engine consults it when no rule matched and no model is configured.
type Stage struct {
	Vocab decide.Vocab // culprit_object only with vocabulary v0.2 or later
	Where string       // Config.Where
	Now   func() time.Time
}

// whereOfSignal: the suspect's own place, from signals that name it (the first in this order); nothing else does.
var whereOfSignal = []struct {
	sig   string
	where decide.Where
}{
	{SigUnschedulable, decide.Scheduling},
	{SigImagePull, decide.Image},
	{SigConfigError, decide.StartupConfig},
}

// Confidence (the label-free record in the reason): high when every node between the target and the suspect is
// unhealthy too (the fault visibly propagated), medium when the path passes healthy-looking nodes.
const (
	ConfidenceHigh   = 0.9
	ConfidenceMedium = 0.7
)

// Conclude: a decisive localization (LabelVerdict suspect) → a report-only diagnosis naming the upstream workload
// (diagnosis.target) as the cause and the alerting workload's incident as its symptom; false = abstain (any other
// verdict, the labels absent, the suspect the target itself; the diagnosis then carries only the reason).
func (st Stage) Conclude(s contract.Symptom) (contract.Diagnosis, bool) {
	l := s.Target.Labels
	switch v := l[LabelVerdict]; v {
	case VerdictSuspect:
	case "":
		return abstain(i18n.T("dl.abstain-no-labels")), false
	default:
		return abstain(i18n.T("dl.abstain-verdict", v)), false
	}
	kind, name, ok := strings.Cut(l[LabelSuspect], "/")
	if !ok || name == "" || name == s.Target.Name {
		return abstain(i18n.T("dl.abstain-suspect", l[LabelSuspect])), false
	}
	signals := l[LabelSignals]
	where := decide.Dependency
	if st.Where != "caller" {
		for _, w := range whereOfSignal {
			if hasSignal(signals, w.sig) {
				where = w.where
				break
			}
		}
	}
	category := "dependency_failure"
	if c, ok := axisrules.CategoryForWhere(string(where)); ok {
		category = c
	}
	origin, source := decide.UnknownO, axisrules.SourceFacts
	var paths []string
	if p := l[LabelPaths]; p != "" && !strings.HasSuffix(p, "…") {
		paths = strings.Split(p, ",")
	}
	if l[LabelChange] == "1" && commitFits(where, paths) {
		origin, source = decide.GitopsChange, axisrules.SourceRepo
	}
	confidence := ConfidenceHigh
	if h := l[LabelHealthyOn]; h != "" && h != "none" {
		confidence = ConfidenceMedium
	}
	path := strings.ReplaceAll(l[LabelPath], ">", " → ")
	cause := i18n.T("dl.cause", kind, name, signalText(signals), path, s.Target.Name)
	c := &contract.Conclusion{Cause: cause, Category: category, Layer: contract.L1Config,
		Where: string(where), Origin: string(origin), OriginSource: source}
	if st.Vocab.On() {
		c.CulpritObject = kind + "/" + s.Target.Namespace + "/" + name
	}
	reason := i18n.T("dl.reason", s.Target.Name, kind, name, confidence)
	if origin == decide.GitopsChange {
		reason += "; " + i18n.T("dl.revert-gap", l[LabelCommit], name)
	}
	now := time.Now().UTC()
	if st.Now != nil {
		now = st.Now()
	}
	ev := func(n, v string) contract.Claim {
		return contract.Claim{Evidence: contract.Evidence{Name: n, Source: "literal", Query: v, Text: v, At: now}, Rechecked: true, Holds: true}
	}
	claims := []contract.Claim{ev("deploc_suspect", l[LabelSuspect]), ev("deploc_signals", signals), ev("deploc_path", l[LabelPath])}
	if v := l[LabelHealthyOn]; v != "" && v != "none" {
		claims = append(claims, ev("deploc_healthy_on_path", v))
	}
	if origin == decide.GitopsChange {
		claims = append(claims, ev("deploc_commit", l[LabelCommit]))
	}
	targetKind := "k8s-workload"
	if kind == "Service" { // an external dependency: the Service itself
		targetKind = "Service"
	}
	return contract.Diagnosis{
		Schema:     contract.SchemaDiagnosis,
		ID:         s.ID + "/rule/" + RuleID,
		Symptom:    s.ID,
		By:         "rule",
		Rule:       RuleID,
		Hypotheses: []contract.Hypothesis{{Statement: cause, Claims: claims, Accepted: true}},
		Conclusion: c,
		Target:     &contract.Target{Kind: targetKind, Name: name, Namespace: s.Target.Namespace, Repo: s.Target.Repo},
		ReportOnly: true,
		Reason:     reason,
		At:         now,
	}, true
}

// commitFits: the suspect's commit changed something its place can come from (decide's fix surface; without paths, or
// for a place without a surface, anything fits).
func commitFits(w decide.Where, paths []string) bool {
	surface := axisrules.FixSurface(w)
	if len(surface) == 0 || len(paths) == 0 {
		return true
	}
	for _, p := range paths {
		if axisrules.PathFits(p, surface) {
			return true
		}
	}
	return false
}

func hasSignal(signals, sig string) bool {
	for _, s := range strings.Split(signals, "+") {
		if s == sig {
			return true
		}
	}
	return false
}

func signalText(signals string) string {
	return strings.ReplaceAll(signals, "+", ", ")
}

// abstain: an abstention carrying only its reason (diagnose.StageFunc reads only Reason when ok=false).
func abstain(reason string) contract.Diagnosis { return contract.Diagnosis{Reason: reason} }
