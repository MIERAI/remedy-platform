package kubestate

import (
	"context"
	"fmt"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// LabelReadinessOnly: 1 = the target's pods all run (containers running, nothing waiting, phase Running) and only
// readiness fails — a pod-not-ready symptom that can be the effect of a failing dependency (a readiness probe that
// checks it), unlike pods that cannot run (Pending, unschedulable, image, crash loop). Set at intake (cascade.go).
const LabelReadinessOnly = "remedy_k8s_readiness_only"

// ReadinessProvider: a light intake provider (one `kubectl get` of pods and workloads) for pod-not-ready alerts.
type ReadinessProvider struct {
	Get Getter
}

// Enrich implements port.ContextProvider.
func (p *ReadinessProvider) Enrich(ctx context.Context, s *contract.Symptom) error {
	ns, name := s.Target.Namespace, s.Target.Name
	if s.Kind != "pod-not-ready" || s.Target.Kind != "k8s-workload" || !dnsRe.MatchString(ns) || !dnsRe.MatchString(name) {
		return nil
	}
	objs, err := p.Get.Get(ctx, ns, "pods", "deployments", "statefulsets")
	if err != nil {
		return fmt.Errorf("kubestate: %w", err)
	}
	snap, err := Parse(objs, nil)
	if err != nil {
		return fmt.Errorf("kubestate: %w", err)
	}
	v := snap.ReadinessOnly(name)
	l := make(map[string]string, len(s.Target.Labels)+1)
	for k, x := range s.Target.Labels {
		l[k] = x
	}
	l[LabelReadinessOnly] = b01(v)
	s.Target.Labels = l
	return nil
}

// ReadinessOnly: the workload has pods, every one is Running with all containers running and none waiting, and at
// least one is not Ready.
func (s *Snapshot) ReadinessOnly(name string) bool {
	var w *Workload
	for i := range s.Workloads {
		if s.Workloads[i].Metadata.Name == name {
			w = &s.Workloads[i]
		}
	}
	if w == nil {
		return false
	}
	pods := s.podsOf(w)
	notReady := false
	for _, p := range pods {
		if p.Status.Phase != "Running" || len(p.Status.ContainerStatuses) == 0 {
			return false
		}
		for _, cs := range p.Status.ContainerStatuses {
			if cs.State.Waiting != nil || cs.State.Running == nil {
				return false
			}
		}
		notReady = notReady || !p.ready()
	}
	return len(pods) > 0 && notReady
}
