package prometheus

import (
	"fmt"
	"strings"
)

// QueryLanguage: the QUERY LANGUAGE section of the AI diagnoser's system prompt for this source
// (internal/ai checks for this method by type assertion). It describes exactly what Query does:
// instant queries at the incident time, max over series, the series listing of WithSeriesText.
func (s *Source) QueryLanguage() string {
	n := s.name
	var b strings.Builder
	fmt.Fprintf(&b, `QUERY LANGUAGE (source %q; every query and claim uses "source":%q and one PromQL expression as "expr"):
  PromQL INSTANT queries only. TIME: a query or claim is evaluated at the diagnosis time (eval_at in the alert
  document: now, when the fault has had time to show). To evaluate one at the alert's start (starts_at) instead, add
  the JSON field "at":"start" NEXT TO "expr" — {"source":"…","expr":"…","at":"start"} — never inside the expression.
  A claim about a CHANGE ("restarts rose since the alert started") is two claims: the same expression with
  "at":"start" and without. There is no range API: to look back, put the
  window inside the query: max_over_time(x[1h]), increase(x[30m]), rate(x[5m]), changes(x[1h]), deriv(x[1h]), x offset 1h.
  Result: value = the MAXIMUM over all returned series, n = number of series.`, n, n)
	if s.series > 0 {
		fmt.Fprintf(&b, ` text = up to %d series with their labels, highest value first
  (scrape labels job/instance/service/endpoint/uid/id/image/name are left out). To test a label value in the text,
  expect "contains <value>" (e.g. "contains OOMKilled"); "== <text>" compares the WHOLE text and almost never holds.`, s.series)
	}
	b.WriteString(`
  "(empty)" = no series at that time (wrong metric/labels, or the thing does not exist). For a minimum, sum or count,
  aggregate in the query: min(...), sum(...), count(...). A comparison (x > 0, x == 1) keeps only matching series.
  Always filter by namespace (and pod / container once known). In JSON, escape the quotes: {namespace=\"shop\"}.`)
	if s.maxLen > 0 {
		fmt.Fprintf(&b, " Max %d chars per query.", s.maxLen)
	}
	b.WriteString(`
  FIRST discover what exists instead of guessing metric names (applications name them differently, e.g. rpc_*, http_*):
    group by (__name__) ({namespace="<ns>",__name__=~"<prefix>.*"})   lists metric names in the text
  Label names: pods "pod", containers "container", Deployments "deployment", Jobs "job_name" (not "name"), CronJobs "cronjob".
  Containers and pods (kube-state-metrics, cAdvisor; replace <ns>, <pod>, <container>):
    restarts            increase(kube_pod_container_status_restarts_total{namespace="<ns>"}[1h])
    why it last died    kube_pod_container_status_last_terminated_reason{namespace="<ns>"} == 1   (text: reason="OOMKilled" | "Error" | "Completed")
                        kube_pod_container_status_last_terminated_exitcode{namespace="<ns>"}   (137 SIGKILL/OOM, 143 SIGTERM, 1/2 app error)
    waiting             kube_pod_container_status_waiting_reason{namespace="<ns>"} == 1   (CrashLoopBackOff, ImagePullBackOff, CreateContainerConfigError)
    not ready / pending kube_pod_status_ready{namespace="<ns>",condition="false"} == 1 ; kube_pod_status_phase{namespace="<ns>",phase="Pending"} == 1
    limits / requests   kube_pod_container_resource_limits{namespace="<ns>",resource="memory"} (bytes; resource="cpu" in cores),
                        kube_pod_container_resource_requests{namespace="<ns>",resource="memory"}
    memory              max_over_time(container_memory_working_set_bytes{namespace="<ns>",container!=""}[1h]);
                        growth: deriv(container_memory_working_set_bytes{namespace="<ns>",container="<container>"}[1h]) (bytes/s; ~0 = flat)
    cpu                 rate(container_cpu_usage_seconds_total{namespace="<ns>",container!=""}[5m]) (cores);
                        throttled share: rate(container_cpu_cfs_throttled_periods_total{namespace="<ns>"}[5m]) / rate(container_cpu_cfs_periods_total{namespace="<ns>"}[5m])
  Workloads: kube_deployment_status_replicas_available / kube_deployment_spec_replicas{namespace="<ns>"};
    jobs: kube_job_failed{namespace="<ns>",job_name=~"<cronjob>-.*"} > 0, kube_job_status_failed, kube_job_status_start_time,
    kube_cronjob_status_last_successful_time (unix seconds;
    age = time() - it); scrape targets: up{namespace="<ns>"} == 0; nodes: kube_node_status_condition{status="true",condition=~"MemoryPressure|DiskPressure"} == 1
  Requests (metric names depend on the application; discover them first):
    error ratio  sum(rate(http_requests_total{namespace="<ns>",code=~"5.."}[5m])) / sum(rate(http_requests_total{namespace="<ns>"}[5m]))
    OpenTelemetry names: http_server_request_duration_seconds_count{http_response_status_code}, span metrics
                 traces_span_metrics_calls_total{service_name,span_kind="SPAN_KIND_SERVER",status_code="STATUS_CODE_ERROR"},
                 rpc_server_duration_milliseconds_count{service_name,rpc_grpc_status_code}
    p99 latency  histogram_quantile(0.99, sum by (le) (rate(<histogram>_bucket{namespace="<ns>"}[5m])))  (seconds)
  Alerts: if the incident has an "alert_rule" document, its expr is exactly what fired — start from it: run the
  expr (or its parts) yourself. absent(<selector>) / "metric absent" alerts: the selector matches no series. Find
  which part stopped matching: drop one label at a time from the selector (count by (<label>) (<metric>{<fewer labels>}))
  to tell "target not scraped" (up == 0) from "labels changed" from "series never created because nothing happened"
  (a counter with labels such as route appears only after the first request with that label, and is gone after a
  restart until the next request). Then decide no_traffic vs observability_gap — the target side alone often cannot:
    target side   up{...} == 1 and scrape_samples_scraped{...} > 0 (it is scraped and exports something); the same
                  metric for OTHER routes of the target (count by (route) (<metric>{<target labels>})) present →
                  the instrumentation works; a restart since (kube_pod_start_time) explains lost label series.
    caller side   CHECK IT before concluding: who calls the target? Look for the callers' outbound / client metrics
                  (group by (__name__) ({namespace="<ns>",__name__=~".*(upstream|client|outbound|backend).*"}), or
                  the callers' own request metrics whose route proxies to the target). ~0 calls → no_traffic;
                  calls > 0 while the target's series stays absent → observability_gap (instrumentation / name / scrape).
  Spend your queries so the caller-side check still fits in the query limit.
  Every claim must be a query the platform can re-run as written (same expression, same "at"): only claim
  results you have seen. Numeric expects compare against the max; text expects ("contains OOMKilled") against the
  series text.
`)
	return b.String()
}

// QueryExamples: PromQL examples for the PROTOCOL section of the AI prompt.
func (s *Source) QueryExamples() (string, string, string, string) {
	return `increase(kube_pod_container_status_restarts_total{namespace="shop"}[1h])`,
		`kube_pod_container_status_last_terminated_reason{namespace="shop"} == 1`,
		`max_over_time(kube_pod_container_status_last_terminated_exitcode{namespace="shop"}[1h])`,
		"== 137"
}
