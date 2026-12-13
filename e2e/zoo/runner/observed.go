package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// observed: "" when Prometheus sees this lane (one of its targets is scraped and one of its alert rules is loaded), else
// what it does not see yet. On a cluster just built neither holds for a minute or two (the operator's new config reaches
// the Prometheus pod with the kubelet's next volume sync), and "no alert" then only means "nothing looked": 2026-12-13, a
// freshly built lane passed its quiet wait 70 s before its first scrape. The quiet wait counts a clean poll only when it
// is also observed.
func (r *runner) observed() string {
	ss, err := r.query(`count(up{namespace="` + r.ns + `"} == 1)`)
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}
	if len(ss) == 0 {
		return "no target of " + r.ns + " scraped yet"
	}
	n, err := r.alertRulesOf(r.ns)
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}
	if n == 0 {
		return "no alert rule of " + r.ns + " loaded yet"
	}
	return ""
}

// alertRulesOf: how many loaded alert rules carry the label namespace=ns (the zoo's SLO and service rules do).
func (r *runner) alertRulesOf(ns string) (int, error) {
	if err := r.ensurePF(); err != nil {
		return 0, err
	}
	cl := &http.Client{Timeout: 20 * time.Second}
	resp, err := cl.Get(r.promURL() + "/api/v1/rules?type=alert")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var body struct {
		Status string `json:"status"`
		Data   struct {
			Groups []struct {
				Rules []struct {
					Labels map[string]string `json:"labels"`
				} `json:"rules"`
			} `json:"groups"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, err
	}
	if body.Status != "success" {
		return 0, fmt.Errorf("prometheus rules: %s", body.Status)
	}
	n := 0
	for _, g := range body.Data.Groups {
		for _, rl := range g.Rules {
			if rl.Labels["namespace"] == ns {
				n++
			}
		}
	}
	return n, nil
}

// pokePrometheus: a new PodMonitor or PrometheusRule reaches the Prometheus pod as a mounted Secret / ConfigMap that the
// kubelet refreshes only at its next sync of the pod (1-2 minutes; 2026-12-13: a new cluster was scraped 104 s after its
// PodMonitor was made). A change to the pod's annotations makes the kubelet sync it now; the config reloader then reloads.
func (r *runner) pokePrometheus(ctx context.Context) {
	if _, err := r.kubectl(ctx, "-n", "monitoring", "annotate", "pod", "-l", "app.kubernetes.io/name=prometheus",
		"remedy.zoo/poked="+fmt.Sprint(time.Now().Unix()), "--overwrite"); err != nil {
		log.Printf("reset: poke prometheus: %v", err)
	}
}

// needsPoke: the alerts the quiet wait sees that a Prometheus without its newest config would also show.
func needsPoke(alerts []string) bool {
	for _, a := range alerts {
		if strings.HasPrefix(a, "not observed: ") || strings.HasPrefix(a, "SLOMetricAbsent") {
			return true
		}
	}
	return false
}
