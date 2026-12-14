package domain

import (
	"regexp"
	"strconv"
	"strings"
)

// Reading kubectl text (tables and describe output) into signals. Generic kubectl formats; an adapter that has the
// objects themselves (the live kube_state context) uses its own facts (FromSymptom).

// Row: one row of a kubectl table, by column header.
type Row map[string]string

// Table parses a kubectl table: the first line is the header; columns are split at the header's column starts.
// Lines before a NAME header (messages such as "No resources found") give no rows.
func Table(text string) []Row {
	lines := nonEmpty(text)
	if len(lines) < 2 || !strings.HasPrefix(strings.TrimSpace(lines[0]), "NAME") {
		return nil
	}
	head := lines[0]
	var starts []int
	var names []string
	for i := 0; i < len(head); {
		for i < len(head) && head[i] == ' ' {
			i++
		}
		if i >= len(head) {
			break
		}
		j := i
		for j < len(head) && !(head[j] == ' ' && (j+1 >= len(head) || head[j+1] == ' ')) {
			j++
		}
		starts = append(starts, i)
		names = append(names, strings.TrimSpace(head[i:j]))
		i = j
	}
	var rows []Row
	for _, l := range lines[1:] {
		r := Row{}
		for c := range starts {
			a, b := starts[c], len(l)
			if c+1 < len(starts) {
				b = starts[c+1]
			}
			if a >= len(l) {
				break
			}
			r[names[c]] = strings.TrimSpace(l[a:min(b, len(l))])
		}
		if r["NAME"] != "" {
			rows = append(rows, r)
		}
	}
	return rows
}

func nonEmpty(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, strings.TrimRight(l, " "))
		}
	}
	return out
}

// Ratio reads "a/b" (READY columns); ok=false when it is not one.
func Ratio(s string) (a, b int, ok bool) {
	x, y, found := strings.Cut(strings.TrimSpace(s), "/")
	if !found {
		return 0, 0, false
	}
	var e1, e2 error
	a, e1 = strconv.Atoi(x)
	b, e2 = strconv.Atoi(y)
	return a, b, e1 == nil && e2 == nil
}

// Restarts reads the RESTARTS column ("2 (28s ago)" → 2).
func Restarts(s string) int {
	f := strings.Fields(s)
	if len(f) == 0 {
		return 0
	}
	n, _ := strconv.Atoi(f[0])
	return n
}

// PodUnhealthy: a pod row that is not running and ready, or has restarted.
func PodUnhealthy(r Row) bool {
	st := r["STATUS"]
	if st != "Running" && st != "Completed" && st != "Succeeded" {
		return true
	}
	if a, b, ok := Ratio(r["READY"]); ok && a < b {
		return true
	}
	return Restarts(r["RESTARTS"]) > 0
}

// PodStatusSignal: the signal a pod's STATUS column gives by itself ("" = none; Pending / ContainerCreating / Init
// need the pod's events).
func PodStatusSignal(r Row) string {
	st := r["STATUS"]
	switch {
	case st == "ErrImagePull" || st == "ImagePullBackOff" || st == "InvalidImageName" || strings.HasPrefix(st, "Init:ErrImagePull") || strings.HasPrefix(st, "Init:ImagePullBackOff"):
		return SigImagePull
	case st == "CrashLoopBackOff" || st == "OOMKilled" || st == "Error" || st == "CreateContainerConfigError" || st == "CreateContainerError" || strings.HasPrefix(st, "Init:CrashLoopBackOff") || strings.HasPrefix(st, "Init:Error"):
		return SigCrash
	case st == "Unknown" || st == "NodeLost":
		return SigNodeNotReady
	case st == "Running" && Restarts(r["RESTARTS"]) > 0:
		return SigCrash
	}
	return ""
}

// NodeSignal: a node row that is not Ready.
func NodeSignal(r Row) string {
	for _, p := range strings.Split(r["STATUS"], ",") {
		if p == "NotReady" || p == "Unknown" {
			return SigNodeNotReady
		}
	}
	return ""
}

// Event: one event line of describe output.
type Event struct{ Type, Reason, Message string }

var eventLine = regexp.MustCompile(`^\s*(Normal|Warning)\s+(\S+)\s+(.*?)\s{2,}(\S.*?)\s{2,}(.*)$`)

// Events: the events of a describe output (the "Events:" section).
func Events(describe string) []Event {
	i := strings.Index(describe, "\nEvents:")
	if i < 0 {
		return nil
	}
	var out []Event
	for _, l := range strings.Split(describe[i+1:], "\n")[1:] {
		if m := eventLine.FindStringSubmatch(l); m != nil {
			out = append(out, Event{Type: m[1], Reason: m[2], Message: strings.TrimSpace(m[5])})
		}
	}
	return out
}

// DescribeField: the value of a top-level "Key:   value" line of describe output ("" = none).
func DescribeField(describe, key string) string {
	for _, l := range strings.Split(describe, "\n") {
		if strings.HasPrefix(l, key+":") {
			return strings.TrimSpace(strings.TrimPrefix(l, key+":"))
		}
	}
	return ""
}

var (
	reOOM         = regexp.MustCompile(`(?i)oom|out of memory|memory limit`)
	reNodeTaint   = regexp.MustCompile(`node\.kubernetes\.io/(unreachable|not-ready)`)
	reSandbox     = regexp.MustCompile(`(?i)sandbox|container runtime|\bCRI\b|runtime is down|containerd|cri-o|dockershim`)
	rePull        = regexp.MustCompile(`(?i)pull(ing)? image|ErrImagePull|ImagePullBackOff|InvalidImageName|pull access denied|manifest unknown`)
	reCreateRefus = regexp.MustCompile(`(?i)forbidden|exceeded quota|not found|denied the request|admission webhook`)
	reCrashReason = regexp.MustCompile(`^(BackOff|CrashLoopBackOff|OOMKilling|OOMKilled|Unhealthy|FailedMount|FailedAttachVolume|FailedPostStartHook|FailedPreStopHook|Killing)$`)
)

// EventSignals: the signals of one Warning event (generic Kubernetes event reasons and texts). Normal events give none.
func EventSignals(e Event) []string {
	if e.Type != "Warning" {
		return nil
	}
	r, m := e.Reason, e.Message
	switch {
	case r == "NodeNotReady" || r == "NodeLost" || r == "NodeUnreachable":
		return []string{SigNodeNotReady}
	case r == "FailedCreatePodSandBox" || r == "FailedKillPod" || (r == "Failed" || r == "FailedSync") && reSandbox.MatchString(m) && !rePull.MatchString(m):
		if reOOM.MatchString(m) {
			return []string{SigCrash} // the container's own init was OOM-killed: a memory limit, not the runtime
		}
		return []string{SigSandbox}
	case r == "FailedScheduling":
		out := []string{SigUnschedulable}
		if reNodeTaint.MatchString(m) {
			out = append(out, SigNodeNotReady)
		}
		return out
	case r == "FailedCreate":
		if reCreateRefus.MatchString(m) {
			return []string{SigCreateRefused}
		}
		return nil
	case r == "ErrImagePull" || r == "ImagePullBackOff" || r == "InspectFailed" || r == "ErrImageNeverPull" || (r == "Failed" || r == "BackOff") && rePull.MatchString(m):
		return []string{SigImagePull}
	case reCrashReason.MatchString(r):
		return []string{SigCrash}
	case r == "Failed":
		return []string{SigCrash} // a container that failed to start for its own reasons
	}
	return nil
}

var (
	reDBLock   = regexp.MustCompile(`(?i)lock wait|deadlock|could not obtain lock|lock timeout|canceling statement due to lock|blocked by (pid|session|process)`)
	reDBErrors = regexp.MustCompile(`(?i)too many (clients|connections)|remaining connection slots|sqlstate|database (is )?(unavailable|locked)|connection pool (exhausted|timeout)`)
	reConn     = regexp.MustCompile(`(?i)connection refused|connection reset|no such host|i/o timeout|deadline exceeded|name resolution|dial tcp|upstream connect error|code = Unavailable|no route to host|network is unreachable|broken pipe|EOF`)
)

// TextSignal: the signal of one error text (an error log line, an alert's error): database, connection, or a request
// error of the workload itself.
func TextSignal(text string) string {
	switch {
	case reDBLock.MatchString(text):
		return SigDBLock
	case reDBErrors.MatchString(text):
		return SigDBErrors
	case reConn.MatchString(text):
		return SigConnErrors
	}
	return SigRequestErrors
}

var (
	reLatency  = regexp.MustCompile(`(?i)latency|slow|throughput|traffic|\brps\b|qps|packet|network|retrans|timeout`)
	reResource = regexp.MustCompile(`(?i)cpu|memory|\bmem\b|oom|disk|\bfs\b|fs_|file|i/?o\b|thread|goroutine|gc\b|heap`)
)

// AnomalySignal: the signal of one metric anomaly text (an alert's evidence line): resource use or latency / traffic.
// "" = neither.
func AnomalySignal(text string) string {
	switch {
	case reResource.MatchString(text):
		return SigResource
	case reLatency.MatchString(text):
		return SigLatency
	}
	return ""
}
