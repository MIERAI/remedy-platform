package diffdx

import (
	"context"
	"log/slog"
	"regexp"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/context/kubestate"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// Stage: the differential as a diagnosis stage of the model-free path (rules first; this stage next; then the AI or
// report-only). One entry point: Diagnose(symptom) → a conclusion, or abstain (ok=false). Facts come from Collect
// (default FromSymptom: the context providers' facts already on the symptom). Its conclusions are always report-only:
// the action hint (act) is recorded in the reason, nothing is built from it.
type Stage struct {
	Trees *Set
	// Collect: the facts of one symptom (nil = FromSymptom).
	Collect func(ctx context.Context, s contract.Symptom) (Facts, error)
	// Vocab: the where vocabulary the conclusion is resolved in (as the rule engine's).
	Vocab decide.Vocab
}

// RulePrefix: the Rule field of a differential diagnosis ("diffdx:<tree>/<candidate>"); the diagnosis contract has no
// "by" of its own for it, so it is a rule-class diagnosis (deterministic, no model) named by this prefix.
const RulePrefix = "diffdx:"

// Diagnose evaluates the trees over the symptom's facts. ok=false = abstain (the caller goes on to its next stage; the
// diagnosis carries only the reason); an error of Collect is an abstention too (returned for the log).
func (st *Stage) Diagnose(ctx context.Context, s contract.Symptom) (contract.Diagnosis, bool, error) {
	if st == nil || st.Trees == nil {
		return abstain(i18n.T("dx.abstain-no-trees")), false, nil
	}
	collect := st.Collect
	if collect == nil {
		collect = func(_ context.Context, s contract.Symptom) (Facts, error) { return FromSymptom(s), nil }
	}
	f, err := collect(ctx, s)
	if err != nil {
		return abstain(i18n.T("dx.abstain-error", err.Error())), false, err
	}
	res := st.Trees.Evaluate(f)
	if res.Conclusion == nil {
		return abstain(abstainReason(res)), false, nil
	}
	return st.diagnosis(s, res), true, nil
}

// abstain: an abstention carrying only its reason (diagnose.StageFunc reads only Reason when ok=false).
func abstain(reason string) contract.Diagnosis { return contract.Diagnosis{Reason: reason} }

// abstainReason: why the trees did not conclude: no tree entered (no fact evokes a candidate), or what was left in.
func abstainReason(res Result) string {
	entered, left := 0, 0
	for _, o := range res.Trees {
		if o.Entered {
			entered++
			left += len(o.In)
		}
	}
	if entered == 0 {
		return i18n.T("dx.abstain-no-facts", len(res.Trees))
	}
	return i18n.T("dx.abstain", res.Abstain, entered, left, strings.Join(res.Reasons, " | "))
}

func (st *Stage) diagnosis(s contract.Symptom, res Result) contract.Diagnosis {
	c := res.Conclusion
	cause := c.Cause[string(i18n.Current())]
	if cause == "" {
		cause = c.Cause["zh"]
	}
	r := axisrules.ResolveFullIn(st.Vocab, c.Category, c.Where, "", axisrules.FactsOfTarget(s.Target.Name, s.Target.Labels))
	con := &contract.Conclusion{Cause: cause, Category: c.Category, Layer: contract.L1Config, Confidence: res.Confidence,
		Where: string(r.Where), Origin: string(r.Origin), OriginSource: r.Source}
	if st.Vocab.On() {
		con.CulpritObject = c.Culprit
	}
	rule := RulePrefix + c.Tree + "/" + c.Candidate
	d := contract.Diagnosis{
		Schema:     contract.SchemaDiagnosis,
		ID:         s.ID + "/" + rule,
		Symptom:    s.ID,
		By:         "rule",
		Rule:       rule,
		Hypotheses: []contract.Hypothesis{{Statement: cause, Accepted: true}},
		Conclusion: con,
		ReportOnly: true,
		Reason:     i18n.T("dx.reason", c.Tree, c.Candidate, c.Culprit, strings.Join(res.Reasons, " | "), c.Act),
	}
	if kind, name, ok := targetOf(c.Culprit); ok {
		d.Target = &contract.Target{Kind: kind, Name: name, Namespace: s.Target.Namespace}
	}
	return d
}

// targetOf: "<Kind>/<namespace>/<name>" → kind, name.
// Func: the stage as a model-free stage of the rule engine (diagnose.FuncStage of the diagnosis pipeline): an error of the facts
// is logged and is an abstention; an abstention's Reason says why.
func (st *Stage) Func() func(contract.Symptom) (contract.Diagnosis, bool) {
	return func(s contract.Symptom) (contract.Diagnosis, bool) {
		d, ok, err := st.Diagnose(context.Background(), s)
		if err != nil {
			slog.Warn("differential diagnosis abstains on an error", "symptom", s.ID, "err", err)
		}
		return d, ok
	}
}

func targetOf(obj string) (string, string, bool) {
	p := strings.Split(obj, "/")
	if len(p) != 3 || p[0] == "" || p[2] == "" {
		return "", "", false
	}
	return strings.ToLower(p[0]), p[2], true
}

// NodeComponentsAnnotation: the symptom annotation of the node components document (lines "NOT RUNNING: <component>
// on node <node> — Active: <state>"), when a context provider puts one there; absent = no component facts.
const NodeComponentsAnnotation = "remedy.node_components"

var reNotRunning = regexp.MustCompile(`NOT RUNNING: (\S+) on node (\S+) — Active: (.*)$`)

// FromSymptom: the live facts on a symptom (kube_state labels, the node components document). Coarser
// than a kubectl reading: the trees conclude on fewer incidents from it (node components; refusals whose resources
// are not named do not separate quotas).
func FromSymptom(s contract.Symptom) Facts {
	l := s.Target.Labels
	if l == nil {
		l = s.Labels
	}
	f := Facts{Namespace: s.Target.Namespace, Labels: s.Labels}
	if doc := s.Annotations[NodeComponentsAnnotation]; doc != "" {
		for _, line := range strings.Split(doc, "\n") {
			if m := reNotRunning.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
				f.Components = append(f.Components, Component{Node: m[2], Name: m[1], Running: false, State: strings.TrimSpace(m[3])})
			}
		}
	}
	wl := s.Target.Name
	if n, _ := strconv.Atoi(firstNonEmpty(s.Labels[kubestate.LabelUnschedulable], l[kubestate.LabelUnschedulable])); n > 0 {
		for _, c := range strings.Split(firstNonEmpty(s.Labels[kubestate.LabelUnschedulableReason], l[kubestate.LabelUnschedulableReason]), "+") {
			if c == "" || c == "none" {
				continue
			}
			f.Sched = append(f.Sched, SchedReason{Workload: wl, Class: liveSchedClass(c), Text: "kube_state " + c})
		}
	}
	if v := firstNonEmpty(s.Labels[kubestate.LabelCreateFailed], l[kubestate.LabelCreateFailed]); v != "" && v != "none" {
		f.Refusals = append(f.Refusals, Refusal{Workload: wl, Message: "kube_state create_failed=" + v})
	}
	return f
}

// liveSchedClass: kube_state's reason classes in the trees' classes (insufficient_resources does not say which
// resource: it stays its own class and separates nothing).
func liveSchedClass(c string) string {
	switch c {
	case "node_selector", "pod_affinity", "taint", "node_unschedulable", "volume", "pvc_unbound", "pvc_missing":
		return c
	case "insufficient_resources":
		return "insufficient_other"
	}
	return "other"
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}
