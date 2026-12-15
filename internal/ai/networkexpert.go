package ai

// Network expert (domain diagnosis, the network domain): how to read connection errors between services. Callers that
// cannot reach a dependency look the same whether the network path is broken or the request goes to the wrong place —
// a wrong address, port or protocol in the caller's configuration, or a Service whose port / selector does not lead to
// the serving pods. The section has the model check the request's address from both ends before it blames the path or
// a node. Generic Kubernetes / service knowledge: no environment, service or incident is named.
const networkExpertSection = `
CONNECTION ERRORS BETWEEN SERVICES — when callers fail to reach a dependency (connection refused / reset, Unavailable,
name resolution failure, timeout), the network path is only one suspect. The request may go to the wrong place.
Check the request's address from both ends before blaming the path or a node (one to three queries):
  1. The caller's configured target: the host name, port and protocol the calling workload is given (its environment
     variables, args or config: GetAppYAML / DescribeResource of the caller). Does the host name name an existing
     Service, spelled exactly, in the right namespace? Does the port equal that Service's port? Follow the chain: the
     caller to check is the service whose OWN outbound call fails (its own error log names the dependency it cannot
     reach), not only the entry service that reports the error to users.
  2. The Service: port → targetPort against the port the target container really listens on (its containerPort, its
     own port setting, its start-up log line); its selector against the target pods' labels (endpoints empty or
     pointing at other pods); the protocol / port name against what the server speaks (gRPC, HTTP, TLS).
  3. Only when address, port, selector and protocol all agree: the path — NetworkPolicies, DNS, kube-proxy / CNI on
     the caller's node (only callers on one node fail), node network alerts (latency, loss, retransmission), and the
     dependency's own health.
  A dependency that refuses connections while its pods are Running and Ready, with no node or network alert, points
  at a port, selector or protocol mismatch, not at the network. A mismatch is a configuration fault: the culprit is
  the object whose setting is wrong — the caller's workload when its configured address, port or protocol is wrong
  (the dependency and its Service are fine), the Service when its port, targetPort or selector is wrong. Cite both
  sides in the claims (the configured value and the value it should match).
`

// NetworkExpertPrompt: the network expert's section (domain diagnosis).
func NetworkExpertPrompt() string { return networkExpertSection }
