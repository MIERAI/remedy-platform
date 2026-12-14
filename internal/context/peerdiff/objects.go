package peerdiff

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// The Kubernetes objects this package reads, parsed down to what the comparison needs. Secret and ConfigMap values
// are hashed while parsing and never kept: only the per-key hashes (and an object-wide hash) leave the parser, and
// no hash is ever printed (a hash of a short secret can be guessed).

type meta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	Labels            map[string]string `json:"labels"`
	CreationTimestamp time.Time         `json:"creationTimestamp"`
	DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
	OwnerReferences   []struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"ownerReferences"`
	ManagedFields []struct {
		Time *time.Time `json:"time"`
	} `json:"managedFields"`
}

// changedAt: the last write to the object (managedFields), else its creation.
func (m meta) changedAt() time.Time {
	t := m.CreationTimestamp
	for _, f := range m.ManagedFields {
		if f.Time != nil && f.Time.After(t) {
			t = *f.Time
		}
	}
	return t
}

func (m meta) owner() (string, string) {
	if len(m.OwnerReferences) == 0 {
		return "", ""
	}
	return m.OwnerReferences[0].Kind, m.OwnerReferences[0].Name
}

type keyRef struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

type envVar struct {
	Name      string  `json:"name"`
	Value     *string `json:"value"`
	ValueFrom *struct {
		ConfigMapKeyRef *keyRef `json:"configMapKeyRef"`
		SecretKeyRef    *keyRef `json:"secretKeyRef"`
		FieldRef        *struct {
			FieldPath string `json:"fieldPath"`
		} `json:"fieldRef"`
		ResourceFieldRef *struct {
			Resource string `json:"resource"`
		} `json:"resourceFieldRef"`
	} `json:"valueFrom"`
}

type envFrom struct {
	ConfigMapRef *struct {
		Name string `json:"name"`
	} `json:"configMapRef"`
	SecretRef *struct {
		Name string `json:"name"`
	} `json:"secretRef"`
}

type container struct {
	Name           string            `json:"name"`
	Image          string            `json:"image"`
	Command        []string          `json:"command"`
	Args           []string          `json:"args"`
	Env            []envVar          `json:"env"`
	EnvFrom        []envFrom         `json:"envFrom"`
	Resources      map[string]any    `json:"resources"`
	LivenessProbe  json.RawMessage   `json:"livenessProbe"`
	ReadinessProbe json.RawMessage   `json:"readinessProbe"`
	StartupProbe   json.RawMessage   `json:"startupProbe"`
	VolumeMounts   []json.RawMessage `json:"volumeMounts"`
}

type volume struct {
	Name      string `json:"name"`
	ConfigMap *struct {
		Name string `json:"name"`
	} `json:"configMap"`
	Secret *struct {
		SecretName string `json:"secretName"`
	} `json:"secret"`
	PersistentVolumeClaim *struct {
		ClaimName string `json:"claimName"`
	} `json:"persistentVolumeClaim"`
	HostPath *struct {
		Path string `json:"path"`
	} `json:"hostPath"`
	EmptyDir  json.RawMessage `json:"emptyDir"`
	Projected json.RawMessage `json:"projected"`
}

type podSpec struct {
	Containers         []container       `json:"containers"`
	Volumes            []volume          `json:"volumes"`
	NodeSelector       map[string]string `json:"nodeSelector"`
	Affinity           json.RawMessage   `json:"affinity"`
	Tolerations        []map[string]any  `json:"tolerations"`
	ServiceAccountName string            `json:"serviceAccountName"`
	NodeName           string            `json:"nodeName"`
}

type stateTimes struct {
	Waiting *struct {
		Reason string `json:"reason"`
	} `json:"waiting"`
	Running *struct {
		StartedAt time.Time `json:"startedAt"`
	} `json:"running"`
	Terminated *struct {
		StartedAt  time.Time `json:"startedAt"`
		FinishedAt time.Time `json:"finishedAt"`
		Reason     string    `json:"reason"`
	} `json:"terminated"`
}

type containerStatus struct {
	Name      string     `json:"name"`
	Ready     bool       `json:"ready"`
	ImageID   string     `json:"imageID"`
	State     stateTimes `json:"state"`
	LastState stateTimes `json:"lastState"`
}

type pod struct {
	Metadata meta    `json:"metadata"`
	Spec     podSpec `json:"spec"`
	Status   struct {
		Phase      string `json:"phase"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
		ContainerStatuses []containerStatus `json:"containerStatuses"`
	} `json:"status"`
}

func (p pod) ready() bool {
	for _, c := range p.Status.Conditions {
		if c.Type == "Ready" {
			return c.Status == "True"
		}
	}
	return false
}

// configStart: when the pod's containers last read their configuration (env values are resolved when a container
// starts: a crash-looping container re-reads them on every restart). The latest container start, else the pod's
// creation.
func (p pod) configStart() time.Time {
	t := p.Metadata.CreationTimestamp
	for _, cs := range p.Status.ContainerStatuses {
		for _, st := range []stateTimes{cs.State, cs.LastState} {
			if st.Running != nil && st.Running.StartedAt.After(t) {
				t = st.Running.StartedAt
			}
			if st.Terminated != nil && st.Terminated.StartedAt.After(t) {
				t = st.Terminated.StartedAt
			}
		}
	}
	return t
}

// object: a ConfigMap or Secret, its values hashed (per key and as a whole).
type object struct {
	Kind, Name string
	Keys       map[string]string // key → hash of the value
	ChangedAt  time.Time
}

// whole: the hash of all keys and value hashes.
func (o object) whole() string {
	ks := make([]string, 0, len(o.Keys))
	for k := range o.Keys {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	var b strings.Builder
	for _, k := range ks {
		b.WriteString(k + "=" + o.Keys[k] + "\n")
	}
	return hashOf(b.String())
}

func hashOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

// nsState: one namespace's objects.
type nsState struct {
	Namespace string
	Pods      []pod
	rsOwner   map[string][2]string // ReplicaSet name → owner kind, name
	rsHash    map[string]string    // ReplicaSet name → pod-template-hash
	objects   map[string]object    // "ConfigMap/x", "Secret/y"
	secretsOK bool                 // the Secrets could be read (else their values are not compared)
	events    map[string]map[string]int
}

type list[T any] struct {
	Items []T `json:"items"`
}

type item struct {
	Kind     string          `json:"kind"`
	Metadata meta            `json:"metadata"`
	Raw      json.RawMessage `json:"-"`
}

// parseNamespace: pods, replicasets, configmaps (one `get`), Secrets (nil = not readable), events (nil = none).
func parseNamespace(ns string, objs, secrets, events []byte) (*nsState, error) {
	st := &nsState{Namespace: ns, rsOwner: map[string][2]string{}, rsHash: map[string]string{}, objects: map[string]object{},
		events: map[string]map[string]int{}}
	var raw list[json.RawMessage]
	if err := json.Unmarshal(objs, &raw); err != nil {
		return nil, fmt.Errorf("peerdiff: objects: %w", err)
	}
	for _, r := range raw.Items {
		var it item
		if err := json.Unmarshal(r, &it); err != nil {
			continue
		}
		switch it.Kind {
		case "Pod":
			var p pod
			if json.Unmarshal(r, &p) == nil {
				st.Pods = append(st.Pods, p)
			}
		case "ReplicaSet":
			k, n := it.Metadata.owner()
			st.rsOwner[it.Metadata.Name] = [2]string{k, n}
			st.rsHash[it.Metadata.Name] = it.Metadata.Labels["pod-template-hash"]
		case "ConfigMap":
			var cm struct {
				Data       map[string]string `json:"data"`
				BinaryData map[string]string `json:"binaryData"`
			}
			if json.Unmarshal(r, &cm) != nil {
				continue
			}
			o := object{Kind: "ConfigMap", Name: it.Metadata.Name, Keys: map[string]string{}, ChangedAt: it.Metadata.changedAt()}
			for k, v := range cm.Data {
				o.Keys[k] = hashOf(v)
			}
			for k, v := range cm.BinaryData {
				o.Keys[k] = hashOf(decodeB64(v))
			}
			st.objects["ConfigMap/"+o.Name] = o
		}
	}
	sort.Slice(st.Pods, func(i, j int) bool { return st.Pods[i].Metadata.Name < st.Pods[j].Metadata.Name })
	if secrets != nil {
		var sl list[struct {
			Metadata meta              `json:"metadata"`
			Data     map[string]string `json:"data"`
		}]
		if err := json.Unmarshal(secrets, &sl); err == nil {
			st.secretsOK = true
			for _, s := range sl.Items {
				o := object{Kind: "Secret", Name: s.Metadata.Name, Keys: map[string]string{}, ChangedAt: s.Metadata.changedAt()}
				for k, v := range s.Data {
					o.Keys[k] = hashOf(decodeB64(v)) // the value is hashed here and dropped
				}
				st.objects["Secret/"+o.Name] = o
			}
		}
	}
	if events != nil {
		var el list[struct {
			Type           string `json:"type"`
			Reason         string `json:"reason"`
			Count          int    `json:"count"`
			InvolvedObject struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
			} `json:"involvedObject"`
		}]
		if json.Unmarshal(events, &el) == nil {
			for _, e := range el.Items {
				if e.Type != "Warning" || e.InvolvedObject.Kind != "Pod" || !reasonRe.MatchString(e.Reason) {
					continue
				}
				m := st.events[e.InvolvedObject.Name]
				if m == nil {
					m = map[string]int{}
					st.events[e.InvolvedObject.Name] = m
				}
				n := e.Count
				if n < 1 {
					n = 1
				}
				m[e.Reason] += n
			}
		}
	}
	return st, nil
}

func decodeB64(v string) string {
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return v
	}
	return string(b)
}

// workloadOf: the pod's workload (kind, name) from its owner chain; "" for a pod no controller owns.
func (st *nsState) workloadOf(p pod) (string, string) {
	k, n := p.Metadata.owner()
	switch k {
	case "ReplicaSet":
		if o, ok := st.rsOwner[n]; ok && o[0] != "" {
			return o[0], o[1]
		}
		return "ReplicaSet", n
	case "StatefulSet", "DaemonSet":
		return k, n
	}
	return "", ""
}

// revision: the pod's template revision (Deployment: pod-template-hash; StatefulSet / DaemonSet: controller-revision-hash).
func revision(p pod) string {
	if h := p.Metadata.Labels["pod-template-hash"]; h != "" {
		return h
	}
	if h := p.Metadata.Labels["controller-revision-hash"]; h != "" {
		// the StatefulSet's revision label is "<name>-<hash>": the hash is what two namespaces can share
		if i := strings.LastIndex(h, "-"); i >= 0 {
			return h[i+1:]
		}
		return h
	}
	return ""
}

// desiredObjects: the rendered repository objects of interest: workload templates and ConfigMap / Secret values
// (hashed here, like the live ones).
type desiredState struct {
	templates map[string]podSpec // "Deployment/api" → template spec
	objects   map[string]object
}

func parseDesired(desired []map[string]any) *desiredState {
	if len(desired) == 0 {
		return nil
	}
	d := &desiredState{templates: map[string]podSpec{}, objects: map[string]object{}}
	for _, o := range desired {
		kind, _ := o["kind"].(string)
		md, _ := o["metadata"].(map[string]any)
		name, _ := md["name"].(string)
		if name == "" {
			continue
		}
		switch kind {
		case "Deployment", "StatefulSet", "DaemonSet":
			spec, _ := o["spec"].(map[string]any)
			tpl, _ := spec["template"].(map[string]any)
			b, err := json.Marshal(tpl["spec"])
			if err != nil {
				continue
			}
			var ps podSpec
			if json.Unmarshal(b, &ps) == nil {
				d.templates[kind+"/"+name] = ps
			}
		case "ConfigMap", "Secret":
			ob := object{Kind: kind, Name: name, Keys: map[string]string{}}
			if data, ok := o["data"].(map[string]any); ok {
				for k, v := range data {
					s := fmt.Sprint(v)
					if kind == "Secret" {
						s = decodeB64(s)
					}
					ob.Keys[k] = hashOf(s)
				}
			}
			if bd, ok := o["binaryData"].(map[string]any); ok {
				for k, v := range bd {
					ob.Keys[k] = hashOf(decodeB64(fmt.Sprint(v)))
				}
			}
			if sd, ok := o["stringData"].(map[string]any); ok { // a Secret's plain values (the API server merges them into data)
				for k, v := range sd {
					ob.Keys[k] = hashOf(fmt.Sprint(v))
				}
			}
			d.objects[kind+"/"+name] = ob
		}
	}
	return d
}
