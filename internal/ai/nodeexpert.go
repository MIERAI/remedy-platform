package ai

// Node and control-plane expert (the domain expert "node", domainexperts.go; off by default): what an outage of a node or control-plane
// component looks like from the workloads, and how to name it. The evidence comes as the
// document node_components (context/nodecomponents) when the caller provides it; this section only tells the model how
// to read it. Generic Kubernetes knowledge: no environment, service or incident is named.
//
// Naming uses the where vocabulary v0.3 (the place node_component; the expert sets it). The
// distinctions between node_component and its neighbours are in the v0.3 axes section and are not repeated here.
const nodeExpertSection = `
NODE AND CONTROL-PLANE COMPONENTS — some faults are not in the namespace's objects at all but in a component that runs
on a node: kubelet, the container runtime (containerd / cri-o / docker), kube-proxy (or the CNI agent), and the
control plane (kube-scheduler, kube-controller-manager, kube-apiserver, etcd). When the document node_components is
given, read it before the namespace's events: a component that is NOT RUNNING is a fault that explains symptoms far
from it, and events written before it stopped are stale.
  What each outage looks like from the workloads:
    kube-scheduler down          new or recreated pods stay Pending with no node assigned and no new scheduling event
                                 (neither Scheduled nor FailedScheduling); an older FailedCreate / FailedScheduling
                                 whose cause is gone now (the object it missed exists) does not explain them.
    kube-controller-manager down Deployments / ReplicaSets are not reconciled (no new pods for a scale-up or rollout),
                                 endpoints are not updated.
    kubelet down                 that node turns NotReady after a grace period; its pods are not started, restarted or
                                 reported (Pending on that node, Unknown, Terminating); probes on it stop.
    container runtime down       pods on that node cannot be created or restarted (ContainerCreating, sandbox / CRI /
                                 runtime errors in events) while other nodes are fine.
    kube-proxy down              Service addresses stop working from pods on that node (connections to a Service fail
                                 or time out from there) while the target pods are Running, Ready and listed as
                                 endpoints; pods on other nodes reach the same Service.
  Tie the symptom to the node: a node-local outage hurts the workloads on that node (GetResources pods with
  output_wide shows the node of each pod), a control-plane outage hurts what needs that controller, cluster-wide.
  A component that runs now but restarted recently is context, not a fault by itself; prefer the one that is NOT
  RUNNING. A state that could not be read is unknown, not healthy.
  Naming it: a node or control-plane component → where node_component; culprit_object Node/-/<node> (the node the
  component runs on), or the component's pod when it runs as one; the cause names the component and the node
  ("kube-proxy on node X is stopped"). category (no category of its own): kube-scheduler → scheduling_failure;
  kube-proxy or CNI → network_issue; kubelet, container runtime, controller manager, API server, etcd →
  dependency_failure. Claims: cite the component's state from a query of the source (its node service status, e.g.
  "| grep Active:" with "contains inactive") together with the symptom it explains.
`
