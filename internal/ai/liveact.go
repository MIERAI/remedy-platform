package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/live"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// The live action turn (live_actions, synthetic data only; design §6.42): after a diagnosis that ends without a change
// the platform can make (a place a human fixes: database internals, a stray object, an admission object, a process in
// a pod …), one more model call asks for the concrete action a human operator would take, as one of the live ops
// (internal/fixer/live: restart, exec, k8s-delete, k8s-patch) with its target and command, or none. The platform checks
// the shape (op, names, JSON patch) and the safety gate, the allow-list and the repeat limit decide as for any fix.

// LiveActionInput: what the action turn is told.
type LiveActionInput struct {
	Symptom   contract.Symptom
	Diagnosis contract.Diagnosis
	// Sources: the sources a cause check may name (the verifier's).
	Sources []string
	// Namespace: the namespace of the symptom (the default namespace of the action).
	Namespace string
}

type liveReply struct {
	Op        *string `json:"op"`
	Kind      string  `json:"kind"`
	Name      string  `json:"name"`
	Namespace *string `json:"namespace"`
	Container string  `json:"container"`
	Command   string  `json:"command"`
	PatchType string  `json:"patch_type"`
	Patch     any     `json:"patch"`
	Why       string  `json:"why"`
	Check     *struct {
		Source string `json:"source"`
		Query  string `json:"query"`
		Expect string `json:"expect"`
	} `json:"check"`
}

var liveObjRe = regexp.MustCompile(`(?s)\{.*\}`)

// LiveActionPrompt: the prompt of the action turn.
func LiveActionPrompt(in LiveActionInput) string {
	var b strings.Builder
	d, s := in.Diagnosis, in.Symptom
	c := d.Conclusion
	b.WriteString("You are the on-call SRE of a test environment with synthetic data, with the permissions of a human operator. " +
		"The fault below has been diagnosed, but no repository change fixes it. Name the ONE action a human operator would take now to " +
		"remove the cause, or none if no action on the running system would help.\n\n")
	fmt.Fprintf(&b, "SYMPTOM\n  %s on %s/%s: %s\n\n", s.Kind, s.Target.Namespace, s.Target.Name, truncate(s.Summary, 300))
	fmt.Fprintf(&b, "DIAGNOSIS\n  category: %s\n  place: %s\n  origin: %s\n  culprit object: %s\n  cause: %s\n", c.Category, c.Where, c.Origin,
		c.CulpritObject, truncate(c.Cause, 600))
	for _, h := range d.Hypotheses {
		if !h.Accepted {
			continue
		}
		for i, cl := range h.Claims {
			if i >= 6 {
				break
			}
			fmt.Fprintf(&b, "  evidence: %s %s → %s\n", cl.Evidence.Source, truncate(cl.Evidence.Query, 200), truncate(cl.Evidence.Text, 200))
		}
	}
	if d.Reason != "" {
		fmt.Fprintf(&b, "  why no automatic change: %s\n", truncate(d.Reason, 400))
	}
	fmt.Fprintf(&b, `
ACTIONS (namespace defaults to %q; "namespace": "" for a cluster-scoped object)
  restart     rollout restart a Deployment / StatefulSet / DaemonSet, or delete a pod a controller owns (it is recreated)
              {"op":"restart","kind":"Deployment","name":"..."}
  exec        run one shell command in a container (psql for SQL, sysctl, prlimit, kill -CONT <pid>, ...)
              {"op":"exec","kind":"Deployment","name":"postgres","container":"postgres","command":"psql -U app -d app -c 'ALTER ...'"}
  k8s-delete  delete one object of any kind (CronJob, Job, MutatingWebhookConfiguration, Role, ...)
              {"op":"k8s-delete","kind":"cronjob","name":"...","namespace":"..."}
  k8s-patch   patch one object of any kind: patch_type merge | json | strategic, patch = the JSON patch document
              {"op":"k8s-patch","kind":"podmonitor","name":"...","namespace":"...","patch_type":"json","patch":[{"op":"remove","path":"/spec/..."}]}
  none        {"op":null,"why":"..."}
Add "why" (one sentence). Optionally add "check": a query that shows the CAUSE is gone after the action (not the symptom),
`, in.Namespace)
	if len(in.Sources) > 0 {
		fmt.Fprintf(&b, "  on one of the sources %s: {\"source\":..., \"query\":..., \"expect\": \"== 0\"}. Source exec: \"exec:<kind>/<name>[@<container>] <shell command>\";\n"+
			"  its value is the first number the output starts with (else the number of output lines).\n", strings.Join(in.Sources, ", "))
	}
	b.WriteString("Only one action. Reply with exactly one JSON object.\n")
	return b.String()
}

// ParseLiveAction: the model's reply as a live op (nil, why = none). An error = the reply is not usable.
func ParseLiveAction(text string, in LiveActionInput) (*contract.FixSpec, string, error) {
	m := liveObjRe.FindString(text)
	if m == "" {
		return nil, "", errors.New("no JSON object")
	}
	var r liveReply
	if err := json.Unmarshal([]byte(m), &r); err != nil {
		return nil, "", err
	}
	if r.Op == nil || *r.Op == "" || *r.Op == "none" {
		return nil, truncate(r.Why, 300), nil
	}
	op := *r.Op
	ok := false
	for _, o := range live.StructuredOps() {
		ok = ok || o == op
	}
	if !ok {
		return nil, "", fmt.Errorf("op %q: want one of %s or null", op, strings.Join(live.StructuredOps(), ", "))
	}
	ns := in.Namespace
	if r.Namespace != nil {
		ns = *r.Namespace
	}
	f := map[string]any{"kind": r.Kind, "name": r.Name, "namespace": ns}
	switch op {
	case live.OpExec:
		f["command"] = r.Command
		if r.Container != "" {
			f["container"] = r.Container
		}
	case live.OpPatch:
		var p string
		switch t := r.Patch.(type) {
		case string:
			p = t
		case nil:
		default:
			bs, err := json.Marshal(t)
			if err != nil {
				return nil, "", fmt.Errorf("patch: %w", err)
			}
			p = string(bs)
		}
		f["patch"] = p
		if r.PatchType != "" {
			f["patch_type"] = r.PatchType
		}
	}
	if c := r.Check; c != nil && c.Query != "" && c.Expect != "" {
		for _, s := range in.Sources {
			if s == c.Source {
				f[live.FieldCheckSource], f[live.FieldCheckQuery], f[live.FieldCheckExpect] = c.Source, c.Query, c.Expect
			}
		}
	}
	fix := &contract.FixSpec{Plugin: live.Plugin, Op: op, Fields: f}
	if _, err := (&live.Executor{}).Plan(*fix); err != nil {
		return nil, "", err
	}
	return fix, truncate(r.Why, 300), nil
}

// LiveAction: the action turn (one call, one retry when the reply is not usable). Returns the op (nil = none), the
// model's reason, and the calls made (for the incident's cost).
func LiveAction(ctx context.Context, m port.Model, in LiveActionInput) (*contract.FixSpec, string, []contract.AICall, error) {
	n := -1
	if c, ok := m.(interface{ NCalls() int }); ok {
		n = c.NCalls()
	}
	calls := func() []contract.AICall {
		c, ok := m.(interface {
			CallsSince(int) []contract.AICall
		})
		if !ok || n < 0 {
			return nil
		}
		return c.CallsSince(n)
	}
	prompt := LiveActionPrompt(in)
	var last error
	for try := 0; try < 2; try++ {
		text, err := m.Complete(ctx, prompt)
		if err != nil {
			return nil, "", calls(), err
		}
		fix, why, perr := ParseLiveAction(text, in)
		if perr == nil {
			return fix, why, calls(), nil
		}
		last = perr
		prompt = LiveActionPrompt(in) + "\nYour previous reply was not usable: " + perr.Error() + ". Reply with exactly one JSON object.\n"
	}
	return nil, "", calls(), last
}
