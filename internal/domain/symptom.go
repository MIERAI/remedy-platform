package domain

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/context/dbstate"
	"github.com/MIERAI/remedy-platform/internal/context/kubestate"
	"github.com/MIERAI/remedy-platform/internal/context/signals"
	"github.com/MIERAI/remedy-platform/internal/contract"
)

// FromSymptom: the live platform's signals — the facts the context providers have already put on the symptom (kube_state,
// probe signals, db_state, node components) and the alert's name. Called after the providers ran (spec v1 revision B:
// the triage uses the enriched context, not the bare alert). A fact a provider did not deliver ("" = not read) gives
// no signal: unknown is not healthy, and not a domain either.
func FromSymptom(s contract.Symptom) Signals {
	sig := Signals{}
	l := s.Labels
	num := func(k string) float64 {
		v, err := strconv.ParseFloat(strings.TrimSpace(l[k]), 64)
		if err != nil {
			return 0
		}
		return v
	}
	fact := func(k string) string { return k + "=" + l[k] }

	// alert name and summary (generic Kubernetes / service alert names)
	name := l["alertname"] + " " + s.Summary
	for _, a := range alertNames {
		if a.re.MatchString(name) {
			sig.Add(a.sig, "alert "+strings.TrimSpace(name))
		}
	}
	// kube_state
	if num(kubestate.LabelUnschedulable) > 0 {
		sig.Add(SigUnschedulable, fact(kubestate.LabelUnschedulableReason))
	}
	if v := l[kubestate.LabelCreateFailed]; v != "" && v != "none" {
		sig.Add(SigCreateRefused, fact(kubestate.LabelCreateFailed))
	}
	if num(kubestate.LabelCreateQuota) > 0 {
		sig.Add(SigQuotaFull, fact(kubestate.LabelCreateQuota))
	}
	if num(kubestate.LabelInitBlocked) > 0 {
		sig.Add(SigCrash, fact(kubestate.LabelInitBlocked))
	}
	for _, r := range strings.Split(l[kubestate.LabelBlockedReason], "+") {
		switch r {
		case "image_pull":
			sig.Add(SigImagePull, fact(kubestate.LabelBlockedReason))
		case "sandbox":
			sig.Add(SigSandbox, fact(kubestate.LabelBlockedReason))
		case "crashloop", "mount":
			sig.Add(SigCrash, fact(kubestate.LabelBlockedReason))
		}
	}
	if num(kubestate.LabelSvcMisrouted) > 0 {
		sig.Add(SigNoEndpoints, fact(kubestate.LabelSvcMisroutedNames))
	}
	// probes (signals)
	if num(signals.LabelLivenessFailed) > 0 || num(signals.LabelReadinessFailed) > 0 {
		sig.Add(SigCrash, fact(signals.LabelLivenessFailed)+" "+fact(signals.LabelReadinessFailed))
	}
	// database (db_state)
	for _, k := range []string{dbstate.LabelLockWaiters, dbstate.LabelLongTx, dbstate.LabelDeadlocks} {
		if num(k) > 0 {
			sig.Add(SigDBLock, fact(k))
		}
	}
	for _, k := range []string{dbstate.LabelUnavailable, dbstate.LabelRuleAdded, dbstate.LabelRuleChanged, dbstate.LabelTrigAdded,
		dbstate.LabelTrigChanged, dbstate.LabelConsAdded, dbstate.LabelConsChanged, dbstate.LabelSeqLow} {
		if num(k) > 0 {
			sig.Add(SigDBErrors, fact(k))
		}
	}
	// node components (when a provider delivered them)
	if doc := s.Annotations[NodeComponentsAnnotation]; strings.Contains(doc, "NOT RUNNING") {
		for _, line := range strings.Split(doc, "\n") {
			if strings.Contains(line, "NOT RUNNING") {
				sig.Add(SigComponentDown, line)
			}
		}
	}
	return sig
}

// NodeComponentsAnnotation: the annotation of the node_components document (a provider of node and control-plane
// component states puts it on the symptom; none on main yet, so live it is absent and gives no signal). Same key as the
// research branch's context/nodecomponents.Annotation.
const NodeComponentsAnnotation = "remedy.node_components"

// alertNames: alert names that say the domain themselves (the usual kube-prometheus / SLO alert names).
var alertNames = []struct {
	re  *regexp.Regexp
	sig string
}{
	{regexp.MustCompile(`(?i)KubeletDown|KubeSchedulerDown|KubeControllerManagerDown|KubeProxyDown|KubeAPIDown`), SigComponentDown},
	{regexp.MustCompile(`(?i)KubeNodeNotReady|KubeNodeUnreachable|NodeNotReady`), SigNodeNotReady},
	{regexp.MustCompile(`(?i)ImagePull|ErrImage`), SigImagePull},
	{regexp.MustCompile(`(?i)CrashLoop|OOMKill|KubePodNotReady|ContainerRestart`), SigCrash},
	{regexp.MustCompile(`(?i)KubeQuotaExceeded|KubeQuotaFullyUsed`), SigQuotaFull},
	{regexp.MustCompile(`(?i)Latency|SlowRequests|HighResponseTime`), SigLatency},
	{regexp.MustCompile(`(?i)CPUThrottling|MemoryHigh|DiskFull|KubeContainerCPU`), SigResource},
}
