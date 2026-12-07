package kubestate

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Node: the fields read of a node (cluster-scoped; optional evidence — the platform's RBAC may not allow it).
type Node struct {
	Metadata meta `json:"metadata"`
	Spec     struct {
		Taints []struct {
			Key    string `json:"key"`
			Value  string `json:"value"`
			Effect string `json:"effect"`
		} `json:"taints"`
	} `json:"spec"`
}

// ParseNodes reads `kubectl get nodes -o json`; items of another kind are ignored.
func ParseNodes(raw []byte) ([]Node, error) {
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	var out []Node
	for _, r := range list.Items {
		var k struct {
			Kind string `json:"kind"`
		}
		if json.Unmarshal(r, &k) != nil || k.Kind != "Node" {
			continue
		}
		var n Node
		if err := json.Unmarshal(r, &n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// NodeTaints: the NoSchedule / NoExecute taints written after since by a manager that is neither a gitops applier nor
// one of the cluster's own controllers (kubectl taint, a script, a drain tool), as "node key=value:effect". The
// cluster's own lifecycle taints (node.kubernetes.io/*, node.cloudprovider.kubernetes.io/*) are not out of band.
func NodeTaints(nodes []Node, s *Snapshot, since time.Time) []string {
	var out []string
	for _, n := range nodes {
		written := false
		for _, e := range n.Metadata.ManagedFields {
			if e.Time == nil || !e.Time.After(since) || !s.outOfBand(e) || len(e.FieldsV1) == 0 {
				continue
			}
			var fs fieldSet
			if json.Unmarshal(e.FieldsV1, &fs) == nil && fs.sub("f:spec").has("f:taints") {
				written = true
			}
		}
		if !written {
			continue
		}
		for _, t := range n.Spec.Taints {
			if (t.Effect != "NoSchedule" && t.Effect != "NoExecute") || strings.HasPrefix(t.Key, "node.kubernetes.io/") ||
				strings.HasPrefix(t.Key, "node.cloudprovider.kubernetes.io/") {
				continue
			}
			v := t.Key
			if t.Value != "" {
				v += "=" + t.Value
			}
			out = append(out, fmt.Sprintf("%s %s:%s", n.Metadata.Name, v, t.Effect))
		}
	}
	sort.Strings(out)
	return out
}
