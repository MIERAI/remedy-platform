package kubestate

import (
	"sort"
	"strings"
)

// The failing containers of the target (fixes_2026_12_14.container_scope, Provider.ContainerScope; off = no label, as
// before). decide (axisrules.Fixes.ContainerScope) lets a repository commit that added or removed a whole container
// explain a fault of one container's own fields (configuration, credentials, probes, image, code) only when that
// container is one of these: an added sidecar cannot change another container's env, args, probes or image.
//
// Container names only, never their messages or values. "none" = the target's pods were read and no container is
// failing; no label = the target workload was not found (decide: not known).
const LabelFailingContainers = "remedy_k8s_failing_containers" // names, "+"-joined, sorted ("none")

// failingContainers: the names of the containers of the live pods of workload name that are failing — waiting for a
// reason other than being created, terminated with an error, restarted after a termination, or (main containers)
// running but not ready — sorted, "none" when none is; ok false when the workload is not in the snapshot.
func (s *Snapshot) failingContainers(name string) (string, bool) {
	w := s.workload(name)
	if w == nil {
		return "", false
	}
	set := map[string]bool{}
	for _, p := range s.podsOf(w) {
		for _, cs := range p.Status.InitContainerStatuses {
			if failing(cs, true) {
				set[cs.Name] = true
			}
		}
		for _, cs := range p.Status.ContainerStatuses {
			if failing(cs, false) {
				set[cs.Name] = true
			}
		}
	}
	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	return orNoneJoin(names), true
}

// failing: one container status is a failing container (see failingContainers). An init container that completed is
// not ready by design and is not failing.
func failing(cs containerStatus, init bool) bool {
	st := cs.State
	switch {
	case st.Waiting != nil:
		return st.Waiting.Reason != "ContainerCreating" && st.Waiting.Reason != "PodInitializing"
	case st.Terminated != nil && (st.Terminated.ExitCode != 0 || (st.Terminated.Reason != "" && st.Terminated.Reason != "Completed")):
		return true
	case cs.RestartCount > 0 && cs.LastState.Terminated != nil:
		return true
	}
	return !init && st.Running != nil && !cs.Ready
}

// containerScopeLabel: the label for the target with the switch on (nil otherwise, or without the workload).
func (p *Provider) containerScopeLabel(s *Snapshot, f Facts) map[string]string {
	if !p.ContainerScope || !f.Workload.Found {
		return nil
	}
	v, ok := s.failingContainers(f.Workload.Name)
	if !ok || strings.TrimSpace(v) == "" {
		return nil
	}
	return map[string]string{LabelFailingContainers: v}
}
