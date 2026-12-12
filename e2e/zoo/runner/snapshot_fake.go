package main

// The fake commands of a replay (design 13.3, 13.4): a `kubectl` and a `psql` that answer from a snapshot
// (snapshot.go). They run as subcommands of this binary (`runner fakekubectl|fakepsql <snapshot dir> args...`) behind two
// wrapper scripts, so the replayed remedy's sources call them like the real tools.
//
// Semantics, item by item from the manifest:
//
//	ok / empty        the frozen answer (empty: an empty list, a success)
//	absent-kind       the real message: the cluster had no such resource type
//	error / timeout / denied
//	                  the ORIGINAL error text of the live collection, exit 1
//	not-run           ReplayError: it was not collected (never an empty answer)
//	not in the manifest
//	                  ReplayError: not in this snapshot (never an empty answer)
//	an operation the replay does not implement (kubectl describe/exec/..., a free SQL statement)
//	                  ReplayUnsupportedOperation, exit 1: never an empty or invented answer, so the model cannot take a
//	                  limit of the replay for a fact of the cluster
//	a file whose content hash differs from the manifest
//	                  ReplayError (the replay's own fault, never disguised as a cluster error)

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/source/pgobserve"
)

func (m *SnapManifest) item(id string) *SnapItem {
	for i := range m.Items {
		if m.Items[i].ID == id {
			return &m.Items[i]
		}
	}
	return nil
}

func replayErr(errOut io.Writer, f string, a ...any) int {
	fmt.Fprintf(errOut, "ReplayError: "+f+"\n", a...)
	return 1
}

func replayUnsupported(errOut io.Writer, op string) int {
	fmt.Fprintf(errOut, "ReplayUnsupportedOperation: %s is not supported by this replay snapshot (evidence mode SNAPSHOT_REPLAY_FIXED: kubectl get and logs, the fixed database queries)\n", op)
	return 1
}

// readFrozen: the item's file, its content hash checked against the manifest.
func readFrozen(snap string, it *SnapItem) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(snap, filepath.FromSlash(it.File)))
	if err != nil {
		return nil, fmt.Errorf("%s: %v", it.ID, err)
	}
	if got := sha(b); got != it.SHA256 {
		return nil, fmt.Errorf("%s: content hash %s does not match the manifest (%s)", it.ID, got[:12], it.SHA256[:12])
	}
	return b, nil
}

// statusFailure: for a status that is not a frozen answer, say what the live collection said. handled is false for ok / empty.
func statusFailure(it *SnapItem, errOut io.Writer) (handled bool, code int) {
	switch it.Status {
	case stOK, stEmpty:
		return false, 0
	case stAbsentKind:
		msg := it.OriginalError
		if msg == "" {
			msg = "error: the server doesn't have a resource type " + strconv.Quote(strings.TrimPrefix(it.ID, "kube/"))
		}
		fmt.Fprintln(errOut, msg)
		return true, 1
	case stError, stTimeout, stDenied:
		msg := it.OriginalError
		if msg == "" {
			msg = "error: " + it.Status
		}
		fmt.Fprintln(errOut, msg)
		return true, 1
	}
	return true, replayErr(errOut, "%s was not collected (status %s): the snapshot cannot answer it", it.ID, it.Status)
}

// fakeKubectl answers `kubectl get <kind> [-n ns | -A] -o json` and `kubectl logs ...`. Global flags the sources add
// (--kubeconfig, --context, --request-timeout, in one or two words) are ignored. Returns the exit code.
func fakeKubectl(snap string, args []string, out, errOut io.Writer) int {
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--kubeconfig" || a == "--context" || a == "--request-timeout":
			i++
		case strings.HasPrefix(a, "--request-timeout"), strings.HasPrefix(a, "--kubeconfig="), strings.HasPrefix(a, "--context="):
		default:
			rest = append(rest, a)
		}
	}
	if len(rest) == 0 {
		return replayUnsupported(errOut, "kubectl without a command")
	}
	m, err := verifyOne(snap)
	if err != nil {
		return replayErr(errOut, "%v", err)
	}
	switch rest[0] {
	case "get":
		return fakeGet(snap, m, rest[1:], out, errOut)
	case "logs":
		return fakeLogs(snap, m, rest[1:], out, errOut)
	}
	return replayUnsupported(errOut, "kubectl "+rest[0])
}

// verifyOne: the manifest only (each file is checked when it is read; a full check happens when a replay starts).
func verifyOne(snap string) (*SnapManifest, error) {
	m, err := loadManifest(snap)
	if err != nil {
		return nil, fmt.Errorf("snapshot manifest: %v", err)
	}
	if m.SnapshotID != snapshotID(m) {
		return nil, fmt.Errorf("snapshot id %s does not match the manifest content: the manifest was changed", m.SnapshotID)
	}
	return m, nil
}

func fakeGet(snap string, m *SnapManifest, args []string, out, errOut io.Writer) int {
	var kind, ns string
	all := false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-n" || a == "--namespace":
			if i+1 < len(args) {
				ns = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--namespace="):
			ns = strings.TrimPrefix(a, "--namespace=")
		case a == "-A" || a == "--all-namespaces":
			all = true
		case a == "-o" || a == "--output":
			if i+1 < len(args) && args[i+1] != "json" {
				return replayUnsupported(errOut, "kubectl get -o "+args[i+1])
			}
			i++
		case strings.HasPrefix(a, "-"):
			return replayUnsupported(errOut, "kubectl get "+a)
		case kind == "":
			kind = a
		default:
			return replayUnsupported(errOut, "kubectl get with a name")
		}
	}
	if kind == "" {
		return replayUnsupported(errOut, "kubectl get without a kind")
	}
	it := m.item("kube/" + kind)
	if it == nil {
		return replayErr(errOut, "kind %q is not in this snapshot (it was not collected)", kind)
	}
	if h, code := statusFailure(it, errOut); h {
		return code
	}
	b, err := readFrozen(snap, it)
	if err != nil {
		return replayErr(errOut, "%v", err)
	}
	if all || ns == "" {
		_, _ = out.Write(b)
		return 0
	}
	var list struct {
		APIVersion string           `json:"apiVersion"`
		Kind       string           `json:"kind"`
		Items      []map[string]any `json:"items"`
	}
	if json.Unmarshal(b, &list) != nil {
		return replayErr(errOut, "%s: the frozen file is not a list", it.ID)
	}
	namespaced, kept := false, list.Items[:0:0]
	for _, o := range list.Items {
		md, _ := o["metadata"].(map[string]any)
		n, has := md["namespace"].(string)
		namespaced = namespaced || has
		if has && n == ns {
			kept = append(kept, o)
		}
	}
	if namespaced { // a cluster-scoped kind ignores -n, as kubectl does
		list.Items = kept
	}
	_ = json.NewEncoder(out).Encode(list)
	return 0
}

func fakeLogs(snap string, m *SnapManifest, args []string, out, errOut io.Writer) int {
	var ns, pod, container string
	tail, prev := 0, false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-n" && i+1 < len(args):
			ns = args[i+1]
			i++
		case a == "-c" && i+1 < len(args):
			container = args[i+1]
			i++
		case strings.HasPrefix(a, "--tail="):
			tail, _ = strconv.Atoi(strings.TrimPrefix(a, "--tail="))
		case a == "--previous":
			prev = true
		case a == "-f" || a == "--follow" || strings.HasPrefix(a, "--since") || a == "--timestamps":
			return replayUnsupported(errOut, "kubectl logs "+a)
		case strings.HasPrefix(a, "-"):
		case pod == "":
			pod = a
		}
	}
	id := "logs/" + ns + "/" + pod + "/" + container
	if prev {
		id += ".prev"
	}
	it := m.item(id)
	if it == nil {
		fmt.Fprintf(errOut, "Error from server (NotFound): pods %q not found\n", pod)
		return 1
	}
	if h, code := statusFailure(it, errOut); h {
		return code
	}
	if it.File == "" || it.Status == stEmpty && it.Bytes == 0 {
		return 0
	}
	b, err := readFrozen(snap, it)
	if err != nil {
		return replayErr(errOut, "%v", err)
	}
	var lines []string
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if tail > 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	for _, l := range lines {
		fmt.Fprintln(out, l)
	}
	return 0
}

// fakePsql answers the fixed database queries (`-c <sql>`) from the snapshot and nothing else.
func fakePsql(snap string, args []string, out, errOut io.Writer) int {
	sql := ""
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-c" {
			sql = args[i+1]
		}
	}
	m, err := verifyOne(snap)
	if err != nil {
		return replayErr(errOut, "%v", err)
	}
	for name, q := range pgobserve.Queries {
		if q != sql {
			continue
		}
		it := m.item("pg/" + name)
		if it == nil {
			return replayErr(errOut, "the fixed query %q is not in this snapshot (it was not collected)", name)
		}
		if it.QuerySHA256 != sha([]byte(q)) {
			return replayErr(errOut, "the snapshot's result of %q is for another version of the query (definition hash differs)", name)
		}
		if h, code := statusFailure(it, errOut); h {
			return code
		}
		if it.File == "" {
			return 0
		}
		b, err := readFrozen(snap, it)
		if err != nil {
			return replayErr(errOut, "%v", err)
		}
		_, _ = out.Write(b)
		return 0
	}
	return replayUnsupported(errOut, "a free SQL statement")
}

// writeFakeBins: shell wrappers in dir for the replayed remedy (kubectl / psql) that call this binary's fake commands.
func writeFakeBins(dir, self, snap string) (kubectl, psql string, err error) {
	for name, sub := range map[string]string{"kubectl": "fakekubectl", "psql": "fakepsql"} {
		p := filepath.Join(dir, "fakebin", name)
		if err = os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return
		}
		body := fmt.Sprintf("#!/bin/sh\nexec %q %s %q \"$@\"\n", self, sub, snap)
		if err = os.WriteFile(p, []byte(body), 0o755); err != nil {
			return
		}
		if name == "kubectl" {
			kubectl = p
		} else {
			psql = p
		}
	}
	return
}

// fakeMain: `runner fakekubectl|fakepsql <snapshot dir> args...` (the wrappers above).
func fakeMain(args []string) (int, bool) {
	if len(args) < 3 || (args[0] != "fakekubectl" && args[0] != "fakepsql") {
		return 0, false
	}
	if args[0] == "fakekubectl" {
		return fakeKubectl(args[1], args[2:], os.Stdout, os.Stderr), true
	}
	return fakePsql(args[1], args[2:], os.Stdout, os.Stderr), true
}
