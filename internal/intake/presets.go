package intake

import "sort"

// Symptom kinds produced by the presets (rules match on them with when.symptom).
const (
	KindLatencyBurn      = "latency-burn"      // an SLO on request latency burns its error budget
	KindAvailabilityBurn = "availability-burn" // an SLO on success ratio burns its error budget
	KindProbeFailure     = "probe-failure"     // a black-box probe SLO burns
	KindFreshnessBurn    = "freshness-burn"    // an SLO on the age of something (backup, batch run) burns
	KindSLIAbsent        = "sli-absent"        // the SLI series of an SLO is missing: the SLO is blind
	KindCrashLoop        = "crash-loop"
	KindPodNotReady      = "pod-not-ready"
	KindRolloutStuck     = "rollout-stuck"
	KindJobFailed        = "job-failed"
	KindCPUThrottling    = "cpu-throttling"
	KindVolumeFilling    = "volume-filling"
	KindTargetDown       = "target-down"
	KindNode             = "node"
	KindMonitoring       = "monitoring"   // the monitoring stack itself (Prometheus, Alertmanager, exporters)
	KindTrafficDrop      = "traffic-drop" // a service's requests (or a consumer's consumption) dropped far below usual, or stopped
	KindConsumerLag      = "consumer-lag" // an async consumer's backlog keeps growing
)

// podName: a Deployment's pod name (<deployment>-<replicaset hash>-<pod hash>) → the Deployment.
// StatefulSet pods (<name>-<ordinal>) and anything else are kept as they are.
const podName = `(.+)-[a-z0-9]{8,10}-[a-z0-9]{5}`

// Presets: product-level mapping rule lists an instance config can name in intake.alerts.presets.
// They are tried after the instance's own rules (so an instance can ignore or remap alerts first) in
// the order the instance lists them. They encode public label conventions only — no environment.
var Presets = map[string][]AlertRule{
	// meta-alerts that say nothing about a target: the dead man's switch and the inhibition helper.
	"ignore-meta": {
		{Alert: "Watchdog|DeadMansSwitch|InfoInhibitor", Ignore: true},
		{Match: map[string]string{"severity": "none"}, Ignore: true},
	},
	// slo-platform (Pyrra-style multi-window burn-rate alerts): ErrorBudgetBurn per SLO and burn
	// window (one incident per SLO: the mapping's identity is the slo label), SLOMetricAbsent tickets.
	// The SLO's kind is read from its labels: slo_probe (black-box probe), slo_age (freshness),
	// latency in the SLO / SLI name; everything else is a ratio (availability) SLO.
	"slo-platform": {
		{Alert: "SLOMetricAbsent", Kind: KindSLIAbsent},
		{Alert: "ErrorBudgetBurn", Match: map[string]string{"slo_probe": ".+"}, Kind: KindProbeFailure},
		{Alert: "ErrorBudgetBurn", Match: map[string]string{"slo_age": ".+"}, Kind: KindFreshnessBurn},
		{Alert: "ErrorBudgetBurn", Match: map[string]string{"slo": ".*latency.*"}, Kind: KindLatencyBurn},
		{Alert: "ErrorBudgetBurn", Match: map[string]string{"sli": ".*latency.*"}, Kind: KindLatencyBurn},
		{Alert: "ErrorBudgetBurn", Kind: KindAvailabilityBurn},
	},
	// deploy/alerts/service-red.yaml + consumer-lag.yaml: per-service RED alerts from OTel semconv metrics and Kafka
	// consumer-group alerts. The target is the service (service label) / the consumer group.
	"service-red": {
		{Alert: "RemedyServiceErrorRatio", Kind: KindAvailabilityBurn, Target: serviceLabels("service")},
		{Alert: "RemedyServiceLatencyHigh", Kind: KindLatencyBurn, Target: serviceLabels("service")},
		{Alert: "RemedyServiceTrafficDrop", Kind: KindTrafficDrop, Target: serviceLabels("service")},
		// most of a namespace's traffic gone at once (users cut off upstream): one alert, on the entry service
		{Alert: "RemedyNamespaceTrafficDrop", Kind: KindTrafficDrop, Target: serviceLabels("service")},
		{Alert: "RemedyConsumerLagGrowing", Kind: KindConsumerLag, Target: serviceLabels("consumergroup")},
		{Alert: "RemedyConsumerThroughputDrop", Kind: KindTrafficDrop, Target: serviceLabels("consumergroup")},
	},
	// kube-prometheus default alerts about workloads. The target comes from the label naming the
	// object (pod, deployment, job_name, ...), not from service/job/pod of the exporter that was scraped.
	"kube-prometheus": {
		{Alert: "KubePodCrashLooping", Kind: KindCrashLoop, Target: objectLabels("pod"), NamePattern: podName},
		// deploy/alerts/kube-container-restarts.yaml: restarts growing / OOM-killed, whether or not an SLO burns
		{Alert: "KubeContainerRestartsGrowing|KubeContainerOOMKilled", Kind: KindCrashLoop, Target: objectLabels("pod"), NamePattern: podName},
		{Alert: "KubePodNotReady|KubeContainerWaiting", Kind: KindPodNotReady, Target: objectLabels("pod"), NamePattern: podName},
		{Alert: "KubeDeployment.*", Kind: KindRolloutStuck, Target: objectLabels("deployment")},
		{Alert: "KubeStatefulSet.*", Kind: KindRolloutStuck, Target: objectLabels("statefulset")},
		{Alert: "KubeDaemonSet.*", Kind: KindRolloutStuck, Target: objectLabels("daemonset")},
		{Alert: "KubeHpa.*", Kind: KindRolloutStuck, Target: objectLabels("horizontalpodautoscaler")},
		{Alert: "KubeJobFailed|KubeJobNotCompleted", Kind: KindJobFailed, Target: objectLabels("job_name"), NamePattern: `(.+)-[0-9]+`},
		// deploy/alerts/kube-job-failures-repeated.yaml: the owner (CronJob …) whose Jobs keep failing
		{Alert: "KubeJobFailuresRepeated", Kind: KindJobFailed, Target: objectLabels("owner_name")},
		// same file: the owner whose Job pod cannot start (image pull / container config), so the Job never fails
		{Alert: "KubeJobPodsStuck", Kind: KindJobFailed, Target: objectLabels("owner_name")},
		{Alert: "CPUThrottlingHigh", Kind: KindCPUThrottling, Target: objectLabels("pod"), NamePattern: podName},
		{Alert: "KubePersistentVolume.*", Kind: KindVolumeFilling, Target: objectLabels("persistentvolumeclaim")},
		{Alert: "TargetDown", Kind: KindTargetDown, Target: objectLabels("service", "job")},
		{Alert: "Node.*|KubeNode.*|Kubelet.*", Kind: KindNode, Target: &TargetLabels{Name: []string{"node", "instance"}}},
		{Alert: "Prometheus.*|Alertmanager.*|KubeStateMetrics.*|ConfigReloader.*", Kind: KindMonitoring, Target: objectLabels("service", "job")},
	},
}

func serviceLabels(name ...string) *TargetLabels {
	return &TargetLabels{Namespace: []string{"namespace"}, Name: name}
}

func objectLabels(name ...string) *TargetLabels {
	return &TargetLabels{Namespace: []string{"namespace"}, Name: name}
}

// PresetNames: sorted preset names.
func PresetNames() []string {
	out := make([]string, 0, len(Presets))
	for k := range Presets {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
