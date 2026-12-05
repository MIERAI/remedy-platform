package ai

import (
	"regexp"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// EvidenceTarget (design §6.18): the workload the accepted evidence is about, when it is not the incident's subject.
// A caller's SLO incident diagnosed with the callee's category (its pods Pending, its probe failing) has the fault in
// the callee: the diagnosis records the callee as its target. Read from the claims' own queries — PromQL label
// matchers on pod / deployment / statefulset / daemonset / container and `logs:<ns>/<workload>` expressions. Only when
// no accepted claim is about the subject and exactly one other workload is named; otherwise nil (the subject).
func EvidenceTarget(hyps []contract.Hypothesis, s contract.Symptom) *contract.Target {
	objs := map[string]contract.Target{}
	subject := false
	for _, h := range hyps {
		if !h.Accepted {
			continue
		}
		for _, c := range h.Claims {
			if namesSubject(c.Evidence.Query, s.Target.Name) {
				subject = true
			}
			for _, t := range queryObjects(c.Evidence.Query, s.Target.Namespace) {
				if t.Namespace == s.Target.Namespace && t.Name == s.Target.Name {
					subject = true
					continue
				}
				objs[t.Namespace+"/"+t.Name] = t
			}
		}
	}
	if subject || len(objs) != 1 {
		return nil
	}
	for _, t := range objs {
		return &t
	}
	return nil
}

var (
	matcherRe  = regexp.MustCompile(`\b(pod|deployment|statefulset|daemonset|namespace)\s*(=~|=)\s*"([^"]*)"`)
	podOrdRe   = regexp.MustCompile(`^(.+)-[0-9]+$`)
	podHashRe  = regexp.MustCompile(`^(.+?)-(?:[a-z0-9]{6,10}-)?[a-z0-9]{5}$`)
	logsExprRe = regexp.MustCompile(`^logs:([a-z0-9-]+)/([a-z0-9-]+)`)
)

// evidenceTarget: the diagnosis's target from its evidence, and the consistency check that goes with it — a change
// the platform would land on the subject (any fix but a resync of another object; any mitigation) does not act where
// the evidence puts the fault: it is dropped, the incident is reported with the target.
func evidenceTarget(d *contract.Diagnosis, s contract.Symptom) {
	t := EvidenceTarget(d.Hypotheses, s)
	if t == nil {
		return
	}
	d.Target = t
	name := t.Namespace + "/" + t.Name
	if f := d.Fix; f != nil && PlatformTarget(f, s) == nil {
		d.Fix = nil
		d.Reason = joinReason(d.Reason, i18n.T("ai.fix-other-object", name, s.Target.Namespace+"/"+s.Target.Name))
	}
	if d.Mitigation != nil {
		d.Mitigation = nil
		d.Reason = joinReason(d.Reason, i18n.T("ai.mit-other-object", name))
	}
}

var anyMatcherRe = regexp.MustCompile(`\b[a-zA-Z_][a-zA-Z0-9_]*\s*(=~|=)\s*"([^"]*)"`)

// namesSubject: any label matcher of the query names the subject (service="web", app=~"web.*", job="web" …).
func namesSubject(q, name string) bool {
	if name == "" {
		return false
	}
	for _, m := range anyMatcherRe.FindAllStringSubmatch(q, -1) {
		if workloadName("", m[1], m[2]) == name {
			return true
		}
	}
	return false
}

// queryObjects: the workloads one query names (namespace from its matcher, else ns).
func queryObjects(q, ns string) []contract.Target {
	if m := logsExprRe.FindStringSubmatch(strings.TrimSpace(q)); m != nil {
		return []contract.Target{{Kind: "k8s-workload", Namespace: m[1], Name: m[2]}}
	}
	// one selector {…} at a time: a namespace matcher belongs to the names in the same braces
	var out []contract.Target
	for _, sel := range regexp.MustCompile(`\{[^}]*\}`).FindAllString(q, -1) {
		n := ns
		var names []string
		for _, m := range matcherRe.FindAllStringSubmatch(sel, -1) {
			v := m[3]
			if m[1] == "namespace" {
				if m[2] == "=" && v != "" {
					n = v
				}
				continue
			}
			if w := workloadName(m[1], m[2], v); w != "" {
				names = append(names, w)
			}
		}
		for _, w := range names {
			out = append(out, contract.Target{Kind: "k8s-workload", Namespace: n, Name: w})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// workloadName: the workload a matcher value names ("" = not one name: a wide regex, an alternation).
func workloadName(label, op, v string) string {
	if op == "=~" {
		v = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(v, ".*"), "-"), ".+")
		v = strings.TrimSuffix(v, "-")
		if strings.ContainsAny(v, `|()[]*+?\^$.`) {
			return ""
		}
	}
	if v == "" {
		return ""
	}
	if label == "pod" {
		if op == "=" {
			if m := podOrdRe.FindStringSubmatch(v); m != nil { // a StatefulSet's pod
				return m[1]
			}
			if m := podHashRe.FindStringSubmatch(v); m != nil {
				return m[1]
			}
		}
	}
	return v
}

// dependencyLabelRe: label matchers that name the other side of a call, seen from the caller (service meshes,
// OpenTelemetry, client libraries): destination_workload, upstream, peer_service, server_address, target_service …
// The callee's own series are also named by service / job / app labels.
var dependencyLabelRe = regexp.MustCompile(`\b((?:destination|dest|upstream|peer|server|target|callee|dependency|remote)[a-z_]*|service|job|app|app_kubernetes_io_name)\s*(=~|=)\s*"([^"]*)"`)

// infraRe: scrape jobs of the monitoring stack itself, never a dependency.
var infraRe = regexp.MustCompile(`(?i)(kube-state-metrics|node-exporter|kubelet|cadvisor|apiserver|prometheus|blackbox)`)

var (
	failMetricRe = regexp.MustCompile(`(?i)(error|errors|fail|5\.\.|5xx|"5|timeout|refus|unavail|latency|duration|seconds_bucket|restart|reset|dropped|retries)`)
	downMetricRe = regexp.MustCompile(`(?i)(\bup\b|ready|available|replicas)`)
	logFailRe    = regexp.MustCompile(`(?i)(error|fail|refus|timeout|unavailable|reset|unreachable)`)
)

// failing: a verified claim that shows something failing (more errors / latency / timeouts, or down / not ready),
// not merely that it exists or is healthy.
func failing(c contract.Claim) bool {
	if !c.Rechecked || !c.Holds {
		return false
	}
	q, e := c.Evidence.Query, strings.TrimSpace(c.Expect)
	switch {
	case strings.HasPrefix(q, "logs:"):
		return logFailRe.MatchString(q + " " + e)
	case strings.HasPrefix(e, ">"):
		return failMetricRe.MatchString(q)
	case strings.HasPrefix(e, "<") || strings.HasPrefix(e, "=="):
		return downMetricRe.MatchString(q) && !failMetricRe.MatchString(q)
	}
	return false
}

// DependencyTarget: the dependency a dependency_failure conclusion is about — named by a verified claim that shows
// it failing: the callee's own error rate / latency / readiness (pod / deployment … matchers, logs:<ns>/<workload>),
// or failing calls to it seen from the caller (destination / upstream / peer … labels). Exactly one dependency other
// than the subject, else nil.
func DependencyTarget(hyps []contract.Hypothesis, s contract.Symptom) *contract.Target {
	deps := map[string]contract.Target{}
	for _, h := range hyps {
		if !h.Accepted {
			continue
		}
		for _, c := range h.Claims {
			if !failing(c) {
				continue
			}
			ts := queryObjects(c.Evidence.Query, s.Target.Namespace)
			for _, m := range dependencyLabelRe.FindAllStringSubmatch(c.Evidence.Query, -1) {
				if w := workloadName("", m[2], m[3]); w != "" && !infraRe.MatchString(w) {
					ts = append(ts, contract.Target{Kind: "k8s-workload", Namespace: s.Target.Namespace, Name: w})
				}
			}
			for _, t := range ts {
				if t.Name != s.Target.Name || t.Namespace != s.Target.Namespace {
					deps[t.Namespace+"/"+t.Name] = t
				}
			}
		}
	}
	if len(deps) != 1 {
		return nil
	}
	for _, t := range deps {
		return &t
	}
	return nil
}

// dependencyCheck: a dependency_failure conclusion names its dependency through a verified claim — that dependency
// becomes the target. Without one the target is not guessed: it stays on the symptom and the reason says the
// dependency was not shown. (Downgrading the category to unknown instead cost correct categories in the replay A/B:
// the model often shows the failure without naming the callee.)
func dependencyCheck(d *contract.Diagnosis, s contract.Symptom) {
	c := d.Conclusion
	if c == nil || c.Category != "dependency_failure" {
		return
	}
	if t := DependencyTarget(d.Hypotheses, s); t != nil {
		d.Target = t
		return
	}
	// a platform fact: exactly one Service the target is configured to call is missing / has no endpoint (kube_state)
	if n := s.Target.Labels["remedy_k8s_dep_broken_name"]; n != "" && n != "none" {
		d.Target = &contract.Target{Kind: "Service", Name: n, Namespace: s.Target.Namespace}
		return
	}
	d.Target = nil
	d.Reason = joinReason(d.Reason, i18n.T("ai.dep-unverified"))
}
