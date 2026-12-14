package diffdx

import (
	"regexp"
	"strconv"
	"strings"
)

// Reading kubectl describe text into Facts fields. Generic kubectl output formats only.

var (
	reProbeType = regexp.MustCompile(`^(http-get|grpc|tcp-socket|exec)\s+(\S+)?`)
	reProbeKV   = regexp.MustCompile(`(delay|timeout|period|#success|#failure)=(\d+)`)
	rePortNum   = regexp.MustCompile(`:(\d+)(/|$)`)
)

// ParseProbe reads a describe probe line ("http-get http://:8080/healthz delay=5s timeout=1s period=10s #success=1
// #failure=3", "grpc <pod>:9555 delay=...", "tcp-socket :6379 delay=..."). nil when it is not one.
func ParseProbe(s string) *Probe {
	s = strings.TrimSpace(s)
	m := reProbeType.FindStringSubmatch(s)
	if m == nil {
		return nil
	}
	p := &Probe{Type: m[1]}
	target := m[2]
	if p.Type == "http-get" {
		if i := strings.Index(target, "://"); i >= 0 {
			rest := target[i+3:]
			hostport, path, _ := strings.Cut(rest, "/")
			p.Path = "/" + path
			target = hostport
		}
	}
	if p.Type != "exec" {
		if pm := rePortNum.FindStringSubmatch(target); pm != nil {
			p.Port, _ = strconv.Atoi(pm[1])
		}
	}
	for _, kv := range reProbeKV.FindAllStringSubmatch(s, -1) {
		n, _ := strconv.Atoi(kv[2])
		switch kv[1] {
		case "delay":
			p.Delay = n
		case "timeout":
			p.Timeout = n
		case "period":
			p.Period = n
		case "#success":
			p.Success = n
		case "#failure":
			p.Failure = n
		}
	}
	return p
}

var rePortSpec = regexp.MustCompile(`(\d+)/(TCP|UDP|SCTP)`)

// ParsePorts reads a describe "Port:" / "Ports:" value ("8080/TCP", "8080/TCP, 9090/UDP"); "<none>" gives none.
func ParsePorts(s string) []Port {
	var out []Port
	for _, m := range rePortSpec.FindAllStringSubmatch(s, -1) {
		n, _ := strconv.Atoi(m[1])
		out = append(out, Port{Number: n, Protocol: m[2]})
	}
	return out
}

// ParseLabels reads "k=v,k2=v2" (or describe's "k=v" lines joined); "<none>" gives nil.
func ParseLabels(s string) map[string]string {
	s = strings.TrimSpace(s)
	if s == "" || s == "<none>" {
		return nil
	}
	out := map[string]string{}
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' }) {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if ok && k != "" {
			out[k] = v
		}
	}
	return out
}

// DescribePod fills the describe facts of a pod (node, selector, ports, last state, probes, env). Only the first
// container's probes / ports are read when there are several (the first is the application's in the usual layout).
func DescribePod(p *Pod, text string) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	inLast, inEnv, inSel, inMounts := false, false, false, false
	containers := 0
	for _, l := range lines {
		t := strings.TrimSpace(l)
		indent := len(l) - len(strings.TrimLeft(l, " "))
		key, val, hasColon := strings.Cut(t, ":")
		val = strings.TrimSpace(val)
		if indent == 0 && hasColon {
			inSel = false
			switch key {
			case "Node":
				n, _, _ := strings.Cut(val, "/")
				if n != "<none>" {
					p.Node = n
				}
			case "Node-Selectors":
				p.NodeSelector = ParseLabels(val)
				inSel = true
			case "Containers":
				containers = 1
			case "Init Containers":
				containers = -1
			case "Conditions", "Volumes", "Events", "QoS Class", "Tolerations":
				if containers > 0 {
					containers = 2
				}
			}
			inEnv = false
			continue
		}
		if inSel && indent > 0 && strings.Contains(t, "=") && !hasColon {
			k, v, _ := strings.Cut(t, "=")
			if p.NodeSelector == nil {
				p.NodeSelector = map[string]string{}
			}
			p.NodeSelector[k] = v
			continue
		}
		if containers != 1 {
			continue
		}
		// container section: "  <name>:" at indent 2 starts a container; only the first is read
		if indent == 2 && strings.HasSuffix(t, ":") && !strings.Contains(strings.TrimSuffix(t, ":"), " ") {
			if p.Ports != nil || p.Liveness != nil || p.Readiness != nil || p.LastReason != "" {
				containers = 2
			}
			continue
		}
		if indent == 4 && hasColon {
			inLast, inEnv, inMounts = key == "Last State", key == "Environment", key == "Mounts"
			switch key {
			case "Port", "Ports":
				p.Ports = append(p.Ports, ParsePorts(val)...)
			case "Liveness":
				p.Liveness = ParseProbe(val)
			case "Readiness":
				p.Readiness = ParseProbe(val)
			}
			continue
		}
		if inLast && indent >= 6 && hasColon {
			switch key {
			case "Reason":
				p.LastReason = val
			case "Exit Code":
				p.ExitCode, _ = strconv.Atoi(val)
			}
		}
		if inMounts && indent >= 6 {
			if _, rest, ok := strings.Cut(t, " from "); ok {
				vol, _, _ := strings.Cut(rest, " ")
				if !strings.HasPrefix(vol, "kube-api-access") {
					p.Mounts = append(p.Mounts, vol)
				}
			}
		}
		if inEnv && indent >= 6 && hasColon && val != "" {
			if p.Env == nil {
				p.Env = map[string]string{}
			}
			p.Env[key] = val
		}
	}
}

var (
	reAvail    = regexp.MustCompile(`nodes are available:\s*(.*)`)
	reFragment = regexp.MustCompile(`^(\d+)\s+(.*)$`)
)

// SchedFragments splits a FailedScheduling message ("0/4 nodes are available: 1 node(s) had untolerated taint
// {node-role.kubernetes.io/control-plane: }, 3 Insufficient cpu. preemption: ...") into its "N <reason>" fragments.
func SchedFragments(msg string) []SchedReason {
	m := reAvail.FindStringSubmatch(msg)
	if m == nil {
		return []SchedReason{{Text: msg, Class: SchedClass(msg)}}
	}
	body := m[1]
	if i := strings.Index(body, " preemption:"); i >= 0 {
		body = body[:i]
	}
	body = strings.TrimSuffix(strings.TrimSpace(body), ".")
	var parts []string
	depth, start := 0, 0
	for i, r := range body {
		switch r {
		case '{', '(', '[':
			depth++
		case '}', ')', ']':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, body[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, body[start:])
	var out []SchedReason
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		r := SchedReason{Text: p}
		if fm := reFragment.FindStringSubmatch(p); fm != nil {
			r.Count, _ = strconv.Atoi(fm[1])
		}
		r.Class = SchedClass(p)
		r.NodeFault = regexp.MustCompile(`node\.kubernetes\.io/(not-ready|unreachable)`).MatchString(p)
		r.Background = regexp.MustCompile(`node-role\.kubernetes\.io/(master|control-plane)`).MatchString(p)
		out = append(out, r)
	}
	return out
}

// SchedClass: the class of one scheduler reason fragment.
func SchedClass(s string) string {
	m := strings.ToLower(s)
	switch {
	case strings.Contains(m, "anti-affinity") || strings.Contains(m, "pod affinity"):
		return "pod_affinity"
	case strings.Contains(m, "node affinity/selector") || strings.Contains(m, "didn't match node selector"):
		return "node_selector"
	case strings.Contains(m, "insufficient cpu"):
		return "insufficient_cpu"
	case strings.Contains(m, "insufficient memory"):
		return "insufficient_memory"
	case strings.Contains(m, "insufficient ") || strings.Contains(m, "too many pods"):
		return "insufficient_other"
	case strings.Contains(m, "untolerated taint") || strings.Contains(m, "had taint"):
		return "taint"
	case strings.Contains(m, "were unschedulable") || strings.Contains(m, "was unschedulable"):
		return "node_unschedulable"
	case strings.Contains(m, "unbound immediate persistentvolumeclaims") || strings.Contains(m, "unbound persistentvolumeclaim"):
		return "pvc_unbound"
	case strings.Contains(m, "persistentvolumeclaim") && strings.Contains(m, "not found"):
		return "pvc_missing"
	case strings.Contains(m, "volume node affinity") || strings.Contains(m, "persistent volumes") || strings.Contains(m, "volume"):
		return "volume"
	}
	return "other"
}

var (
	reQuota     = regexp.MustCompile(`exceeded quota:\s*([^,]+),\s*requested:\s*(.*?),\s*used:`)
	reQuotaItem = regexp.MustCompile(`([a-zA-Z0-9_./-]+)=`)
	reAccount   = regexp.MustCompile(`service account [^/\s]+/([^:\s]+)`)
)

// ParseRefusal reads a FailedCreate message: the quota and the resources an "exceeded quota" names.
func ParseRefusal(workload, msg string) Refusal {
	r := Refusal{Workload: workload, Message: msg}
	if m := reQuota.FindStringSubmatch(msg); m != nil {
		r.Quota = strings.TrimSpace(m[1])
		for _, it := range reQuotaItem.FindAllStringSubmatch(m[2], -1) {
			r.Exceeded = append(r.Exceeded, it[1])
		}
	}
	if m := reAccount.FindStringSubmatch(msg); m != nil {
		r.Account = m[1]
	}
	return r
}

// WorkloadOfPod: the workload part of a pod name made by a ReplicaSet ("web-6d4cf56db6-abcde" → "web") or a
// StatefulSet ("db-0" → "db").
func WorkloadOfPod(name string) string {
	f := strings.Split(name, "-")
	if len(f) > 2 && len(f[len(f)-1]) == 5 {
		return strings.Join(f[:len(f)-2], "-")
	}
	if len(f) > 1 {
		if _, err := strconv.Atoi(f[len(f)-1]); err == nil {
			return strings.Join(f[:len(f)-1], "-")
		}
	}
	return name
}

// WorkloadOfReplicaSet: "web-6d4cf56db6" → "web".
func WorkloadOfReplicaSet(name string) string {
	if i := strings.LastIndex(name, "-"); i > 0 {
		return name[:i]
	}
	return name
}
