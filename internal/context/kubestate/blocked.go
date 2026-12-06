package kubestate

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Blocked pods (design: evidence PR-A). A pod that is scheduled but whose main container does not run — stuck in
// ContainerCreating (FailedMount, FailedCreatePodSandBox), an image that cannot be pulled, a crash loop — has no
// condition that says why; the reason is in the container's waiting state, its last termination, and the Warning
// events of the pod. They are collected here, deterministically, and folded over the workload's pods so a 20-replica
// rollout is one group, not twenty lines.
//
// Bounds (a small model has little context): at most blockedMaxGroups groups per workload, blockedMaxEvents events per
// group, every message cut to blockedMsgLen characters and redacted, the whole section in Text() to blockedBudget.
const (
	blockedMaxGroups = 4
	blockedMaxEvents = 3
	blockedMsgLen    = 240
	blockedBudget    = 1500
	// creatingGrace: ContainerCreating younger than this is normal pod start-up.
	creatingGrace = 30 * time.Second
)

// Reason classes of a blocked pod (label remedy_k8s_blocked_reason).
const (
	BlockImagePull = "image_pull"
	BlockMount     = "mount"
	BlockSandbox   = "sandbox"
	BlockCrashLoop = "crashloop"
	BlockOther     = "other"
)

var waitingClass = map[string]string{
	"ErrImagePull": BlockImagePull, "ImagePullBackOff": BlockImagePull, "InvalidImageName": BlockImagePull,
	"ErrImageNeverPull": BlockImagePull, "CrashLoopBackOff": BlockCrashLoop,
}

// eventClass: the class a Warning event's reason (and message) points at ("" = says nothing about starting).
func eventClass(reason, msg string) string {
	switch reason {
	case "FailedMount", "FailedAttachVolume", "FailedMapVolume":
		return BlockMount
	case "FailedCreatePodSandBox", "FailedCreatePodContainer", "NetworkNotReady":
		return BlockSandbox
	case "ErrImagePull", "ImagePullBackOff", "InspectFailed", "ErrImageNeverPull":
		return BlockImagePull
	case "Failed":
		if l := strings.ToLower(msg); strings.Contains(l, "image") || strings.Contains(l, "pull") {
			return BlockImagePull
		}
	case "BackOff":
		if strings.Contains(msg, "restarting failed container") {
			return BlockCrashLoop
		}
		return BlockImagePull
	}
	return ""
}

// blockedWaiting: the main container of p that is blocked (its state and the class), if any.
func blockedWaiting(p Pod, now time.Time) (container, reason, msg string, ok bool) {
	for _, cs := range p.Status.ContainerStatuses {
		w := cs.State.Waiting
		if w == nil {
			continue
		}
		if _, known := waitingClass[w.Reason]; known {
			return cs.Name, w.Reason, w.Message, true
		}
		if w.Reason == "ContainerCreating" && now.Sub(p.Metadata.CreationTimestamp) > creatingGrace {
			return cs.Name, w.Reason, w.Message, true
		}
	}
	// Pending and scheduled but the kubelet has reported no container yet (volume mount blocks before that)
	if p.Status.Phase == "Pending" && len(p.Status.ContainerStatuses) == 0 && len(p.Spec.Containers) > 0 &&
		p.cond("PodScheduled") != nil && p.cond("PodScheduled").Status == "True" &&
		(p.cond("Initialized") == nil || p.cond("Initialized").Status != "False") && now.Sub(p.Metadata.CreationTimestamp) > creatingGrace {
		return p.Spec.Containers[0].Name, "ContainerCreating", "", true
	}
	return "", "", "", false
}

// eventKey: the fold key and text of a Warning event (pod names folded).
func eventKey(e Event) (key, msg string) {
	msg = podSuffix.ReplaceAllString(truncate(redact(e.Message), blockedMsgLen), "-…")
	return e.InvolvedObject.Kind + " " + e.Reason + " " + msg, msg
}

type blockedGroup struct {
	pods    []string
	class   string
	status  string // "container api waiting ImagePullBackOff: <message>; last terminated: …"
	events  map[string]*blockedEvent
	order   []string
	classes map[string]bool
}

type blockedEvent struct {
	reason, msg string
	n           int
	last        time.Time
}

// blockedPods: the pods of one workload that are blocked, folded into groups, and the event keys they already show
// (eventsFor leaves those out).
func (s *Snapshot) blockedPods(pods []Pod, since, now time.Time) (out []PodIssue, shown map[string]bool, classes []string) {
	groups := map[string]*blockedGroup{}
	var order []string
	for _, p := range pods {
		cname, reason, wmsg, ok := blockedWaiting(p, now)
		if !ok {
			continue
		}
		st := fmt.Sprintf("container %s waiting %s", cname, reason)
		if m := strings.Join(strings.Fields(wmsg), " "); m != "" {
			st += ": " + podSuffix.ReplaceAllString(truncate(redact(m), blockedMsgLen), "-…")
		}
		for _, cs := range p.Status.ContainerStatuses {
			if t := cs.LastState.Terminated; cs.Name == cname && t != nil {
				st += fmt.Sprintf("; last terminated: %s (exit code %d)", noReason(t.Reason), t.ExitCode)
				if m := strings.Join(strings.Fields(t.Message), " "); m != "" {
					st += ": " + truncate(redact(m), 200)
				}
			}
		}
		g := groups[st]
		if g == nil {
			g = &blockedGroup{status: st, events: map[string]*blockedEvent{}, classes: map[string]bool{}}
			if c := waitingClass[reason]; c != "" {
				g.classes[c] = true
			}
			groups[st] = g
			order = append(order, st)
		}
		g.pods = append(g.pods, p.Metadata.Name)
		for _, e := range s.Events {
			if e.InvolvedObject.Kind != "Pod" || e.InvolvedObject.Name != p.Metadata.Name || e.at().Before(since) {
				continue
			}
			k, msg := eventKey(e)
			x := g.events[k]
			if x == nil {
				x = &blockedEvent{reason: e.Reason, msg: msg}
				g.events[k] = x
				g.order = append(g.order, k)
			}
			x.n += max(e.Count, 1)
			if e.at().After(x.last) {
				x.last = e.at()
			}
			if c := eventClass(e.Reason, e.Message); c != "" && !(c == BlockCrashLoop && len(g.classes) > 0) {
				g.classes[c] = true
			}
		}
	}
	shown = map[string]bool{}
	seen := map[string]bool{}
	for i, st := range order {
		g := groups[st]
		if len(g.classes) == 0 {
			g.classes[BlockOther] = true
		}
		var cl []string
		for c := range g.classes {
			cl = append(cl, c)
			seen[c] = true
		}
		sort.Strings(cl)
		evs := make([]*blockedEvent, 0, len(g.order))
		for _, k := range g.order {
			evs = append(evs, g.events[k])
			shown[k] = true
		}
		sort.SliceStable(evs, func(a, b int) bool { return evs[a].last.After(evs[b].last) })
		var b strings.Builder
		fmt.Fprintf(&b, "%d pod(s) (e.g. %s) blocked [pod status]: %s", len(g.pods), g.pods[0], g.status)
		for j, e := range evs {
			if j == blockedMaxEvents {
				fmt.Fprintf(&b, "; +%d more event kinds", len(evs)-j)
				break
			}
			fmt.Fprintf(&b, "; [event Pod %s ×%d, last %s] %s", e.reason, e.n, e.last.UTC().Format("15:04:05"), e.msg)
		}
		if i == blockedMaxGroups {
			break
		}
		out = append(out, PodIssue{Pod: g.pods[0], What: "blocked", Classes: cl, Detail: b.String(), Count: len(g.pods)})
	}
	if len(order) > blockedMaxGroups {
		out = append(out, PodIssue{What: "blocked", Detail: fmt.Sprintf("+%d more groups of blocked pods", len(order)-blockedMaxGroups)})
	}
	for c := range seen {
		classes = append(classes, c)
	}
	sort.Strings(classes)
	return out, shown, classes
}

func noReason(s string) string {
	if s == "" {
		return "no reason"
	}
	return s
}
