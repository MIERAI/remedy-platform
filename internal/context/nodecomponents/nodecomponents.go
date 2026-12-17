// Package nodecomponents: the state of the node and control-plane components (kubelet, container runtime, kube-proxy,
// kube-scheduler, ...) as a document — the evidence of the node expert (ai.NodeExpertPrompt; design: domain
// diagnosis, node / control-plane domain). Its Reader is implemented by the recorded-tool replay (cmd/remedy cobench)
// only so far; a live Reader puts the document on the symptom through Enrich, where domain.FromSymptom and
// diffdx.FromSymptom read it. A component that stopped explains symptoms far from it — pods Pending with no
// scheduling event, a node's pods not started, Service addresses failing from one node — and a model that is left to
// think of checking it rarely does (it reads the namespace's events, finds a stale error there and stops). A document
// that is simply there is not left to the model to remember (the same lesson as externalactors).
//
// Nothing here knows an environment: a Reader lists the nodes (name, status, roles) and reads one component's service
// status on one node (systemctl status text or the like). Which components to read is configuration, with the usual
// Kubernetes ones as defaults. Control-plane components are read on control-plane nodes only (roles master /
// control-plane); when no node carries such a role they are read on every node. A component whose state cannot be read
// is said, not skipped (unknown is not healthy).
package nodecomponents

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Annotation: the document (the AI's "node_components").
const Annotation = "remedy.node_components"

// DocName: the document's name in the prompt.
const DocName = "node_components"

// Lead: the first line of the document (ai.DocMarkers knows it).
const Lead = "Node and control-plane components"

// Defaults: components read on every node / on control-plane nodes.
var (
	DefaultNodeComponents         = []string{"kubelet", "containerd", "kube-proxy"}
	DefaultControlPlaneComponents = []string{"kube-scheduler", "kube-controller-manager", "kube-apiserver", "etcd"}
)

// Limits.
const (
	maxNodes    = 20
	maxLogLines = 3   // last log lines shown for a component that is not running
	maxLineLen  = 220 // characters per shown line
)

// Node: one node as the Reader lists it.
type Node struct {
	Name   string
	Status string // e.g. "Ready", "NotReady", "Ready,SchedulingDisabled"
	Roles  string // e.g. "master", "control-plane", "node", "<none>"
}

// ControlPlane: the node carries a control-plane role.
func (n Node) ControlPlane() bool {
	for _, r := range strings.Split(strings.ToLower(n.Roles), ",") {
		if r = strings.TrimSpace(r); r == "master" || r == "control-plane" {
			return true
		}
	}
	return false
}

// Reader: read-only access to the nodes and their components.
type Reader interface {
	Nodes(ctx context.Context) ([]Node, error)
	// ComponentStatus: the service status of one component on one node (systemctl status text or the like).
	ComponentStatus(ctx context.Context, node, component string) (string, error)
}

// Provider: port.ContextProvider.
type Provider struct {
	R Reader
	// NodeComponents / ControlPlaneComponents: nil = the defaults.
	NodeComponents         []string
	ControlPlaneComponents []string
}

// Enrich implements port.ContextProvider. A failure to read is written into the document; it never fails the symptom.
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	doc := p.Document(ctx)
	if doc == "" {
		return nil
	}
	ann := make(map[string]string, len(s.Annotations)+1)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	ann[Annotation] = doc
	s.Annotations = ann
	return nil
}

// State: one component's state read from its status text.
type State struct {
	Node, Component string
	Running         bool
	Known           bool   // the status text had a state line
	Active          string // the state line without "Active:" (e.g. "inactive (dead) since ...; 2min ago")
	Log             []string
	Err             string
}

var activeRe = regexp.MustCompile(`(?m)^\s*Active:\s*(.+?)\s*$`)

// journalRe: a journal line "Mon DD HH:MM:SS host unit[pid]: message".
var journalRe = regexp.MustCompile(`^[A-Z][a-z]{2} [ 0-9]\d \d\d:\d\d:\d\d `)

// ParseStatus reads a systemctl-status-like text.
func ParseStatus(node, component, text string) State {
	st := State{Node: node, Component: component}
	m := activeRe.FindStringSubmatch(text)
	if m == nil {
		st.Err = clipLine(firstLine(text))
		return st
	}
	st.Known = true
	st.Active = m[1]
	st.Running = strings.HasPrefix(strings.ToLower(m[1]), "active (running)")
	var log []string
	for _, l := range strings.Split(text, "\n") {
		if journalRe.MatchString(strings.TrimSpace(l)) {
			log = append(log, clipLine(strings.TrimSpace(l)))
		}
	}
	if len(log) > maxLogLines {
		log = log[len(log)-maxLogLines:]
	}
	st.Log = log
	return st
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return "empty answer"
	}
	return s
}

func clipLine(s string) string {
	r := []rune(s)
	if len(r) <= maxLineLen {
		return s
	}
	return string(r[:maxLineLen]) + "…"
}

// since: the "...; 6h ago" part of an Active line ("" when there is none).
func since(active string) string {
	if i := strings.LastIndex(active, ";"); i >= 0 {
		return strings.TrimSpace(active[i+1:])
	}
	return ""
}

// Document reads every node's components and renders the document ("" when there is no reader).
func (p *Provider) Document(ctx context.Context) string {
	if p.R == nil {
		return ""
	}
	nodeC, cpC := p.NodeComponents, p.ControlPlaneComponents
	if nodeC == nil {
		nodeC = DefaultNodeComponents
	}
	if cpC == nil {
		cpC = DefaultControlPlaneComponents
	}
	var b strings.Builder
	b.WriteString(Lead + " (service state on each node, read by the platform from the incident snapshot):\n")
	nodes, err := p.R.Nodes(ctx)
	if err != nil {
		fmt.Fprintf(&b, "  nodes could not be listed (%v): component state unknown, which is not the same as healthy\n", err)
		return b.String()
	}
	if len(nodes) == 0 {
		b.WriteString("  no nodes listed: component state unknown, which is not the same as healthy\n")
		return b.String()
	}
	if len(nodes) > maxNodes {
		fmt.Fprintf(&b, "  (%d nodes; the first %d are read)\n", len(nodes), maxNodes)
		nodes = nodes[:maxNodes]
	}
	anyCP := false
	for _, n := range nodes {
		anyCP = anyCP || n.ControlPlane()
	}
	var down, unknown []State
	var rows []string
	for _, n := range nodes {
		var comps []string
		if n.ControlPlane() || !anyCP {
			comps = append(comps, cpC...)
		}
		comps = append(comps, nodeC...)
		role := "worker"
		if n.ControlPlane() {
			role = "control-plane"
		}
		var parts []string
		for _, c := range comps {
			text, err := p.R.ComponentStatus(ctx, n.Name, c)
			var st State
			if err != nil {
				st = State{Node: n.Name, Component: c, Err: clipLine(err.Error())}
			} else {
				st = ParseStatus(n.Name, c, text)
			}
			switch {
			case !st.Known:
				unknown = append(unknown, st)
				parts = append(parts, c+" unknown")
			case st.Running:
				if s := since(st.Active); s != "" {
					parts = append(parts, fmt.Sprintf("%s running (started %s)", c, s))
				} else {
					parts = append(parts, c+" running")
				}
			default:
				down = append(down, st)
				parts = append(parts, c+" NOT RUNNING")
			}
		}
		rows = append(rows, fmt.Sprintf("  %s [%s, node status %s]: %s", n.Name, role, orDash(n.Status), strings.Join(parts, "; ")))
	}
	if len(down) == 0 {
		b.WriteString("  not running: none of the components read\n")
	}
	for _, st := range down {
		fmt.Fprintf(&b, "  NOT RUNNING: %s on node %s — Active: %s\n", st.Component, st.Node, st.Active)
		for _, l := range st.Log {
			fmt.Fprintf(&b, "      %s\n", l)
		}
	}
	for _, r := range rows {
		b.WriteString(r + "\n")
	}
	for _, st := range unknown {
		fmt.Fprintf(&b, "  %s on node %s: state could not be read (%s); unknown is not the same as healthy\n", st.Component, st.Node, st.Err)
	}
	return b.String()
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
