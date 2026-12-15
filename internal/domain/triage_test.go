package domain

import (
	"strings"
	"testing"
)

func sigs(kinds ...string) Signals {
	s := Signals{}
	for _, k := range kinds {
		s.Add(k, "ev "+k)
	}
	return s
}

func TestTriageTable(t *testing.T) {
	for name, tc := range map[string]struct {
		in   Signals
		want string // domains joined by ","; "" = unknown
	}{
		// negatives: nothing seen, or only what every incident shows downstream, names no local fault
		"nothing":                 {sigs(), ""},
		"request errors only":     {sigs(SigRequestErrors), App},
		"connection errors only":  {sigs(SigConnErrors), Network},
		"downstream behind local": {sigs(SigImagePull, SigNoEndpoints, SigConnErrors, SigRequestErrors), Image},
		"no endpoints only":       {sigs(SigNoEndpoints, SigConnErrors, SigRequestErrors), "network,app"},
		// node / control plane
		"component down":         {sigs(SigComponentDown, SigNodeNotReady, SigSandbox), Node},
		"scheduler down":         {sigs(SigComponentDown, SigUnassigned, SigUnschedulable), "node,scheduling"},
		"node not ready + taint": {sigs(SigUnschedulable, SigNodeNotReady), "node,scheduling"},
		"sandbox":                {sigs(SigSandbox), Node},
		"unassigned pending":     {sigs(SigUnassigned), Node},
		// look-alike groups
		"image pull":             {sigs(SigImagePull), Image},
		"unschedulable":          {sigs(SigUnschedulable), Scheduling},
		"quota refused":          {sigs(SigCreateRefused, SigQuotaFull), Admission},
		"quota full only":        {sigs(SigQuotaFull, SigConnErrors), Admission},
		"pvc pending from quota": {sigs(SigUnschedulable, SigCreateRefused), "admission,scheduling"},
		// app / perf / db
		"crash":             {sigs(SigCrash, SigNoEndpoints), App},
		"resource anomaly":  {sigs(SigResource, SigLatency), "app,network"},
		"latency only":      {sigs(SigLatency, SigConnErrors), "network,app"},
		"db lock":           {sigs(SigDBLock, SigRequestErrors), Database},
		"db errors + crash": {sigs(SigCrash, SigDBErrors), "app,database"},
		"at most two":       {sigs(SigComponentDown, SigImagePull, SigUnschedulable, SigCrash), "node,image"},
	} {
		got := Triage(tc.in)
		if strings.Join(got.Domains, ",") != tc.want {
			t.Errorf("%s: got %v want %q (reasons %v)", name, got.Domains, tc.want, got.Reasons)
		}
		if got.Unknown() != (tc.want == "") {
			t.Errorf("%s: Unknown %v", name, got.Unknown())
		}
		if len(got.Domains) > 0 && !strings.Contains(got.Reasons[0], got.Domains[0]) {
			t.Errorf("%s: first reason %q does not name %s", name, got.Reasons[0], got.Domains[0])
		}
	}
}

func TestTriageDeterministic(t *testing.T) {
	s := sigs(SigLatency, SigResource, SigCrash, SigConnErrors)
	a := Triage(s)
	for i := 0; i < 20; i++ {
		if b := Triage(s); strings.Join(b.Domains, ",") != strings.Join(a.Domains, ",") || strings.Join(b.Reasons, "|") != strings.Join(a.Reasons, "|") {
			t.Fatal("not deterministic")
		}
	}
}

func TestSignalsAddBounded(t *testing.T) {
	s := Signals{}
	for i := 0; i < 10; i++ {
		s.Add(SigCrash, strings.Repeat("x", i+1))
	}
	s.Add(SigCrash, "x")
	if len(s[SigCrash]) != maxEvidence {
		t.Fatalf("%d excerpts", len(s[SigCrash]))
	}
	s.Add(SigImagePull, strings.Repeat("y", 1000))
	if len([]rune(s[SigImagePull][0])) > 201 {
		t.Fatal("excerpt not clipped")
	}
}

func TestEventSignals(t *testing.T) {
	for name, tc := range map[string]struct {
		e    Event
		want string
	}{
		"normal ignored":       {Event{"Normal", "Scheduled", "Successfully assigned"}, ""},
		"sandbox":              {Event{"Warning", "FailedCreatePodSandBox", "Failed to create pod sandbox: rpc error: code = Unavailable desc = connection error"}, SigSandbox},
		"sandbox oom = app":    {Event{"Warning", "FailedCreatePodSandBox", "container init was OOM-killed (memory limit too low?)"}, SigCrash},
		"scheduling":           {Event{"Warning", "FailedScheduling", "0/4 nodes are available: 3 Insufficient cpu."}, SigUnschedulable},
		"scheduling not-ready": {Event{"Warning", "FailedScheduling", "1 node(s) had untolerated taint {node.kubernetes.io/unreachable: }"}, SigUnschedulable + "," + SigNodeNotReady},
		"quota":                {Event{"Warning", "FailedCreate", `pods "x-" is forbidden: exceeded quota: q, requested: pods=1`}, SigCreateRefused},
		"service account":      {Event{"Warning", "FailedCreate", `error looking up service account ns/x: serviceaccount "x" not found`}, SigCreateRefused},
		"failed create other":  {Event{"Warning", "FailedCreate", "something transient"}, ""},
		"pull":                 {Event{"Warning", "Failed", `Failed to pull image "r/x:1": not found`}, SigImagePull},
		"pull backoff":         {Event{"Warning", "BackOff", "Back-off pulling image \"r/x\""}, SigImagePull},
		"crash backoff":        {Event{"Warning", "BackOff", "Back-off restarting failed container"}, SigCrash},
		"probe":                {Event{"Warning", "Unhealthy", "Liveness probe failed"}, SigCrash},
		"node not ready":       {Event{"Warning", "NodeNotReady", "Node is not ready"}, SigNodeNotReady},
		"unknown warning":      {Event{"Warning", "SomethingElse", "x"}, ""},
	} {
		if got := strings.Join(EventSignals(tc.e), ","); got != tc.want {
			t.Errorf("%s: got %q want %q", name, got, tc.want)
		}
	}
}

func TestTextAndAnomalySignals(t *testing.T) {
	for in, want := range map[string]string{
		"ERROR: canceling statement due to lock timeout":          SigDBLock,
		"FATAL: sorry, too many clients already":                  SigDBErrors,
		"rpc error: code = Unavailable desc = connection refused": SigConnErrors,
		"dial tcp: lookup api: no such host":                      SigConnErrors,
		"NullPointerException in handler":                         SigRequestErrors,
	} {
		if got := TextSignal(in); got != want {
			t.Errorf("TextSignal(%q) = %s want %s", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"RESOURCE_SATURATION [cpu_cfs]":           SigResource,
		"FILESYSTEM_WRITE_SURGE [fs_write_bytes]": SigResource,
		"LATENCY_DEGRADATION [Slow Response]":     SigLatency,
		"TRAFFIC_ANOMALY [Network Drop]":          SigLatency,
		"AVAILABILITY_MISSING [Data Loss]":        "",
	} {
		if got := AnomalySignal(in); got != want {
			t.Errorf("AnomalySignal(%q) = %q want %q", in, got, want)
		}
	}
}

const podsTable = `NAME                                     READY   STATUS             RESTARTS      AGE
api-84dbdf99d-j9slh                      1/1     Running            0             73s
cart-6dc446b96c-bpxgc                    0/1     Pending            0             71s
web-645c94d6-9jrbk                       1/1     Running            2 (28s ago)   90s
img-7b5ff9bbd7-r2s5r                     0/1     ImagePullBackOff   0             60s
`

func TestTableAndPods(t *testing.T) {
	rows := Table(podsTable)
	if len(rows) != 4 || rows[2]["RESTARTS"] != "2 (28s ago)" || rows[1]["STATUS"] != "Pending" {
		t.Fatalf("rows %v", rows)
	}
	var unhealthy []string
	for _, r := range rows {
		if PodUnhealthy(r) {
			unhealthy = append(unhealthy, r["NAME"][:3]+":"+PodStatusSignal(r))
		}
	}
	if got := strings.Join(unhealthy, " "); got != "car: web:"+SigCrash+" img:"+SigImagePull {
		t.Fatalf("unhealthy %q", got)
	}
	if Table("No resources found in x namespace.") != nil {
		t.Fatal("message parsed as a table")
	}
	if NodeSignal(Row{"STATUS": "Ready,SchedulingDisabled"}) != "" || NodeSignal(Row{"STATUS": "NotReady"}) != SigNodeNotReady {
		t.Fatal("node status")
	}
}

const describePod = `Name:             cart-6dc446b96c-bpxgc
Node:             <none>
Status:           Pending
Events:
  Type     Reason            Age                From               Message
  ----     ------            ----               ----               -------
  Warning  FailedScheduling  85s (x3 over 85s)  default-scheduler  0/4 nodes are available: 4 node(s) didn't match Pod's node affinity/selector.
  Normal   Pulled            2m                 kubelet            Container image "x" already present on machine
`

func TestEventsDescribe(t *testing.T) {
	ev := Events(describePod)
	if len(ev) != 2 || ev[0].Reason != "FailedScheduling" || !strings.HasPrefix(ev[0].Message, "0/4 nodes") || ev[1].Type != "Normal" {
		t.Fatalf("events %+v", ev)
	}
	if DescribeField(describePod, "Node") != "<none>" || Events("Name: x\n") != nil {
		t.Fatal("describe fields")
	}
}
