package server

// Full power in the synthetic lab (design §6.42, user decision 2026-12-17): the platform's AI gets the permissions of a
// human operator, writes included, on an instance whose data class is synthetic — and nowhere else (the configuration
// check refuses every part of this file for personal / production data; product defaults stay off).
//
//	live_actions   after a diagnosis that ends without a change the platform can make, one model turn names the
//	               action a human would take as a live op (restart, exec, k8s-delete, k8s-patch); it goes through the
//	               safety gate (op table, allow-list, repeat limit) and is applied directly, then verified
//	free_repair    instead of one op, a free repair session: the model runs any shell command in the lane's own
//	               environment within a step / time budget (internal/fixer/live free.go), then the same verification
//	exec_evidence  (either block) the source "exec": the diagnosis and the cause checks may run a command in a container
//	action_policy.allow with "*" (allow-list v3: every action, every op) — synthetic only as well
//
// Kept whatever the switches: the audit log of every command (live-audit.jsonl in the state directory unless set;
// nothing runs without it), the verification (symptom, workload health, regression watch, the cause check the action
// names), the restart limits (a live op is a PR record to the repeat limit), and contamination detection for free
// repair (a marker file the runner reads; the run is excluded from scoring).

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/fixer/live"
	"github.com/MIERAI/remedy-platform/internal/forge/direct"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/regress"
	"github.com/MIERAI/remedy-platform/internal/source/kexec"
)

// LiveActionsConfig: remedy.yaml `live_actions:` (nil = off).
type LiveActionsConfig struct {
	Kubeconfig string   `yaml:"kubeconfig"`          // required: an identity that may write (the lane's)
	Kubectl    string   `yaml:"kubectl,omitempty"`   // default kubectl
	Namespace  string   `yaml:"namespace,omitempty"` // the namespace of the exec source (the lane's)
	Timeout    Duration `yaml:"timeout,omitempty"`   // per kubectl call (default 60s)
	Audit      string   `yaml:"audit,omitempty"`     // the audit log (default <state>/live-audit.jsonl)
	// ExecEvidence: the source "exec" for the diagnosis and for the cause checks (needs namespace).
	ExecEvidence bool `yaml:"exec_evidence,omitempty"`
	// Verify: source / within / hold of the check a live op gets when no default of its category and no verify.fallback
	// applies (the triggering alert stops firing). Required.
	Verify *VerifyFallback `yaml:"verify"`
}

// FreeRepairConfig: remedy.yaml `free_repair:` (nil = off).
type FreeRepairConfig struct {
	Kubeconfig string `yaml:"kubeconfig"`
	Kubectl    string `yaml:"kubectl,omitempty"`
	Namespace  string `yaml:"namespace"` // required: the lane's own namespace (the session's current namespace)
	// ForeignNamespaces: a regular expression of the namespaces of other lanes (contamination detection).
	ForeignNamespaces string   `yaml:"foreign_namespaces,omitempty"`
	Repo              string   `yaml:"repo,omitempty"` // the gitops repository cloned into the sandbox
	Steps             int      `yaml:"steps,omitempty"`
	Budget            Duration `yaml:"budget,omitempty"`
	CmdTimeout        Duration `yaml:"command_timeout,omitempty"`
	Audit             string   `yaml:"audit,omitempty"`
	// Marker: the file a contaminated session writes (default <state>/contaminated).
	Marker       string          `yaml:"marker,omitempty"`
	ExecEvidence bool            `yaml:"exec_evidence,omitempty"`
	Verify       *VerifyFallback `yaml:"verify"`
}

// liveOn: one of the two blocks.
func (c *Config) liveOn() bool { return c.LiveActions != nil || c.FreeRepair != nil }

// allowAll: the allow-list names "*" somewhere.
func allowAll(a *AllowConfig) bool {
	if a == nil {
		return false
	}
	lists := [][]string{a.Default, a.Mitigations}
	for _, r := range a.Rules {
		lists = append(lists, r.Actions)
	}
	for _, l := range lists {
		for _, x := range l {
			if x == decide.ActionAll {
				return true
			}
		}
	}
	return false
}

// checkLive: synthetic data only; one of the two blocks; what each needs.
func (c *Config) checkLive() error {
	if allowAll(c.ActionPolicy.Allow) && c.dataClass() != DataSynthetic {
		return fmt.Errorf(`action_policy.allow: "*" (every action) needs data_class: synthetic (an instance with real data names its actions)`)
	}
	if !c.liveOn() {
		return nil
	}
	if c.dataClass() != DataSynthetic {
		return fmt.Errorf("live_actions / free_repair need data_class: synthetic (the AI acts with an operator's permissions only on synthetic data)")
	}
	if c.LiveActions != nil && c.FreeRepair != nil {
		return fmt.Errorf("live_actions and free_repair: turn on one of them (they are two arms of a comparison)")
	}
	if c.AI == nil {
		return fmt.Errorf("live_actions / free_repair need an ai section (the model names the action)")
	}
	if _, ok := c.Sources[kexec.SourceName]; ok {
		return fmt.Errorf("source %q: the name is the exec source's", kexec.SourceName)
	}
	check := func(block, kubeconfig string, v *VerifyFallback) error {
		if kubeconfig == "" {
			return fmt.Errorf("%s.kubeconfig is required (the default kubeconfig is never used)", block)
		}
		if v == nil || v.Source == "" || v.Within == "" {
			return fmt.Errorf("%s.verify {source, within} is required (a change nobody can verify is not made)", block)
		}
		if _, ok := c.Sources[v.Source]; !ok {
			return fmt.Errorf("%s.verify.source %q is not a source", block, v.Source)
		}
		return nil
	}
	if l := c.LiveActions; l != nil {
		if err := check("live_actions", l.Kubeconfig, l.Verify); err != nil {
			return err
		}
		if l.ExecEvidence && l.Namespace == "" {
			return fmt.Errorf("live_actions.exec_evidence needs live_actions.namespace")
		}
	}
	if f := c.FreeRepair; f != nil {
		if err := check("free_repair", f.Kubeconfig, f.Verify); err != nil {
			return err
		}
		if f.Namespace == "" {
			return fmt.Errorf("free_repair.namespace is required (the lane's own namespace)")
		}
		if _, err := regexp.Compile(f.ForeignNamespaces); err != nil {
			return fmt.Errorf("free_repair.foreign_namespaces: %w", err)
		}
		if f.Steps < 0 || f.Steps > 200 || f.Budget < 0 || f.CmdTimeout < 0 {
			return fmt.Errorf("free_repair: steps 0..200, budget and command_timeout not negative")
		}
	}
	return nil
}

// liveAudit: the audit log of the live ops (nil when off).
func (c *Config) liveAudit() *live.Audit {
	p := ""
	switch {
	case c.LiveActions != nil:
		p = c.LiveActions.Audit
	case c.FreeRepair != nil:
		p = c.FreeRepair.Audit
	default:
		return nil
	}
	if p == "" {
		p = filepath.Join(c.State, "live-audit.jsonl")
	}
	return &live.Audit{Path: c.Path(p), Redact: regress.RedactText}
}

// liveExecSource: the source "exec" when a block asks for it (nil = off).
func (c *Config) liveExecSource() *kexec.Source {
	switch {
	case c.LiveActions != nil && c.LiveActions.ExecEvidence:
		l := c.LiveActions
		return &kexec.Source{Kubectl: l.Kubectl, Kubeconfig: c.Path(l.Kubeconfig), Namespace: l.Namespace, Timeout: time.Duration(l.Timeout), Audit: c.liveAudit()}
	case c.FreeRepair != nil && c.FreeRepair.ExecEvidence:
		f := c.FreeRepair
		return &kexec.Source{Kubectl: f.Kubectl, Kubeconfig: c.Path(f.Kubeconfig), Namespace: f.Namespace, Timeout: time.Duration(f.CmdTimeout), Audit: c.liveAudit()}
	}
	return nil
}

// liveSources: the verifier's sources plus exec (the cause checks a live op names may use it).
func (c *Config) liveSources(srcs Sources) {
	if x := c.liveExecSource(); x != nil {
		srcs[kexec.SourceName] = x
	}
}

// checkSources: the sources a live op's cause check may name.
func checkSources(srcs Sources) []string {
	out := make([]string, 0, len(srcs))
	for n := range srcs {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// liveDiagnoser: the diagnoser with the live action turn / the free repair fix after it (d itself when off).
func (c *Config) liveDiagnoser(d port.Diagnoser, fb *AIFallback, srcs Sources) port.Diagnoser {
	if !c.liveOn() || fb == nil || fb.D == nil || d == nil {
		return d
	}
	return &liveDiagnoser{inner: d, model: fb.D.Model, free: c.FreeRepair != nil, sources: checkSources(srcs)}
}

type liveDiagnoser struct {
	inner   port.Diagnoser
	model   port.Model
	free    bool
	sources []string
}

// liveEligible: a conclusion that names a fault but ends without a change the platform makes.
func liveEligible(d contract.Diagnosis) bool {
	c := d.Conclusion
	return c != nil && c.Where != string(decide.NotAFault) && c.Category != "unknown" && c.Category != "graceful_termination_not_incident" &&
		(d.Fix == nil || d.ReportOnly)
}

func (l *liveDiagnoser) Diagnose(ctx context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	d, err := l.inner.Diagnose(ctx, s)
	if err != nil || !liveEligible(d) {
		return d, err
	}
	if l.free {
		d.Fix, d.Target, d.ReportOnly = FreeFix(d, s), nil, false
		d.Reason = joinReason(d.Reason, i18n.T("live.free"))
		return d, nil
	}
	fix, why, calls, aerr := ai.LiveAction(ctx, l.model, ai.LiveActionInput{Symptom: s, Diagnosis: d, Sources: l.sources, Namespace: s.Target.Namespace})
	d.Cost = d.Cost.Add(contract.CostOf(calls))
	switch {
	case aerr != nil:
		d.Reason = joinReason(d.Reason, i18n.T("live.failed", aerr.Error()))
	case fix == nil:
		d.Reason = joinReason(d.Reason, i18n.T("live.none", why))
	default:
		d.Fix, d.Target, d.ReportOnly = fix, nil, false
		d.Reason = joinReason(d.Reason, i18n.T("live.chosen", fix.Op, why))
	}
	return d, nil
}

// FreeFix: the free repair session's change for a diagnosis — the conclusion it starts from, as scalar fields.
func FreeFix(d contract.Diagnosis, s contract.Symptom) *contract.FixSpec {
	c := d.Conclusion
	cut := func(x string, n int) string {
		if r := []rune(x); len(r) > n {
			return string(r[:n])
		}
		return x
	}
	return &contract.FixSpec{Plugin: live.Plugin, Op: live.OpFree, Fields: map[string]any{
		"symptom": cut(s.Summary, 300), "namespace": s.Target.Namespace, "target": s.Target.Name,
		"category": c.Category, "where": c.Where, "culprit": c.CulpritObject, "cause": cut(c.Cause, 300)}}
}

func joinReason(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "; " + b
}

// wireLive: the proposer's fixer gets the live ops (or the free session), its forge and the loop's the pseudo
// repositories of direct changes (proposer and forge themselves when off).
func (c *Config) wireLive(p Proposer, f port.Forge, fb *AIFallback, srcs Sources) (Proposer, port.Forge, error) {
	if !c.liveOn() {
		return p, f, nil
	}
	pa, ok := p.(*ProposeAdapter)
	if !ok || pa.P == nil {
		return nil, nil, fmt.Errorf("live_actions / free_repair need the default proposer")
	}
	audit := c.liveAudit()
	lf := &live.Fixer{Inner: pa.P.Fixer}
	var v *VerifyFallback
	if l := c.LiveActions; l != nil {
		lf.Exec = &live.Executor{Kubectl: l.Kubectl, Kubeconfig: c.Path(l.Kubeconfig), Timeout: time.Duration(l.Timeout), Audit: audit}
		v = l.Verify
	}
	if fr := c.FreeRepair; fr != nil {
		if fb == nil || fb.D == nil {
			return nil, nil, fmt.Errorf("free_repair needs the ai section's model")
		}
		marker := fr.Marker
		if marker == "" {
			marker = filepath.Join(c.State, "contaminated")
		}
		lane := live.Lane{Namespace: fr.Namespace}
		if fr.ForeignNamespaces != "" {
			lane.Foreign = regexp.MustCompile(fr.ForeignNamespaces) // checked at load
		}
		repo := fr.Repo
		if repo != "" && !strings.Contains(repo, "://") {
			repo = c.Path(repo)
		}
		lf.Free = &live.Free{Model: fb.D.Model, Kubectl: fr.Kubectl, Kubeconfig: c.Path(fr.Kubeconfig), Lane: lane, Repo: repo,
			Steps: fr.Steps, Budget: time.Duration(fr.Budget), CmdTimeout: time.Duration(fr.CmdTimeout), Sources: checkSources(srcs),
			Marker: c.Path(marker), Audit: audit}
		v = fr.Verify
	}
	pa.P.Fixer = lf
	pa.P.Forge = direct.Forge{Inner: pa.P.Forge}
	pa.P.LiveVerify = v.spec()
	return pa, direct.Forge{Inner: f}, nil
}
