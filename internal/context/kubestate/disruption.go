package kubestate

import (
	"strconv"
	"time"
)

// Disruption: what happened to the target's pods from shortly before the symptom until now — the facts that tell a
// transient disruption (pods replaced or containers killed, then everything Ready again without any change) from a
// crash loop (containers keep restarting) and from a normal termination (exit 143, SIGTERM).
type Disruption struct {
	Created    int    // pods of the workload created since `from`
	Terminated int    // container terminations (lastState) finished since `from`
	CrashLoop  bool   // a container waits in CrashLoopBackOff, or one that terminated since `from` has restarted ≥ 3 times
	Recovered  bool   // the desired replicas are Ready now and no container waits
	LastExit   string // exit code of the latest termination since `from` ("" = none)
}

// Disruption of the Deployment / StatefulSet called name (nil when there is none).
func (s *Snapshot) Disruption(name string, from time.Time) *Disruption {
	var w *Workload
	for i := range s.Workloads {
		if s.Workloads[i].Metadata.Name == name {
			w = &s.Workloads[i]
		}
	}
	if w == nil {
		return nil
	}
	d := &Disruption{}
	ready, waiting := 0, false
	var last time.Time
	for _, p := range s.podsOf(w) {
		if p.Metadata.CreationTimestamp.After(from) {
			d.Created++
		}
		if p.ready() {
			ready++
		}
		for _, cs := range p.Status.ContainerStatuses {
			if wt := cs.State.Waiting; wt != nil {
				waiting = true
				if wt.Reason == "CrashLoopBackOff" {
					d.CrashLoop = true
				}
			}
			t := cs.LastState.Terminated
			if t == nil || !t.FinishedAt.After(from) {
				continue
			}
			d.Terminated++
			if cs.RestartCount >= 3 { // restarting again and again (a one-off kill restarts once)
				d.CrashLoop = true
			}
			if t.FinishedAt.After(last) {
				last, d.LastExit = t.FinishedAt, strconv.Itoa(t.ExitCode)
			}
		}
	}
	d.Recovered = !waiting && ready >= w.desired() && w.desired() > 0
	return d
}
