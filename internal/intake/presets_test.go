package intake

import (
	"testing"
	"time"
)

// Label sets as slo-platform and kube-prometheus produce them (values made up).
func TestPresets(t *testing.T) {
	m, err := NewMapper(MappingConfig{
		Rules:   []AlertRule{{Match: map[string]string{"namespace": "other-team-.*"}, Ignore: true}},
		Presets: []string{"ignore-meta", "slo-platform", "kube-prometheus", "service-red"},
	})
	if err != nil {
		t.Fatal(err)
	}
	burn := func(extra map[string]string) map[string]string {
		l := map[string]string{"alertname": "ErrorBudgetBurn", "app": "shop", "namespace": "shop-prod", "slo": "shop-api-availability",
			"long": "1h", "short": "5m", "severity": "critical"}
		for k, v := range extra {
			l[k] = v
		}
		return l
	}
	cases := []struct {
		name   string
		labels map[string]string
		kind   string
		ns, nm string
	}{
		{"availability", burn(nil), KindAvailabilityBurn, "shop-prod", "shop"},
		{"latency", burn(map[string]string{"slo": "shop-api-latency"}), KindLatencyBurn, "shop-prod", "shop"},
		{"probe", burn(map[string]string{"slo": "shop-web-probe", "slo_probe": "shop-web-probe"}), KindProbeFailure, "shop-prod", "shop"},
		{"freshness", burn(map[string]string{"slo": "shop-backup", "slo_age": "shop-backup"}), KindFreshnessBurn, "shop-prod", "shop"},
		{"absent", map[string]string{"alertname": "SLOMetricAbsent", "app": "api", "namespace": "shop-dev", "slo": "x", "severity": "ticket"}, KindSLIAbsent, "shop-dev", "api"},
		{"job", map[string]string{"alertname": "KubeJobFailed", "namespace": "backup", "job_name": "offsite-backup-29930117",
			"job": "kube-state-metrics", "service": "kps-kube-state-metrics", "pod": "kps-kube-state-metrics-66d5c85f6-ndpkx"}, KindJobFailed, "backup", "offsite-backup"},
		{"job failures repeated", map[string]string{"alertname": "KubeJobFailuresRepeated", "namespace": "batch", "owner_kind": "CronJob", "owner_name": "report"},
			KindJobFailed, "batch", "report"},
		{"job pods stuck", map[string]string{"alertname": "KubeJobPodsStuck", "namespace": "batch", "owner_kind": "CronJob", "owner_name": "report"},
			KindJobFailed, "batch", "report"},
		{"red namespace traffic", map[string]string{"alertname": "RemedyNamespaceTrafficDrop", "service": "frontend-proxy", "namespace": "astro"}, KindTrafficDrop, "astro", "frontend-proxy"},
		{"red errors", map[string]string{"alertname": "RemedyServiceErrorRatio", "service": "ad", "namespace": "astro"}, KindAvailabilityBurn, "astro", "ad"},
		{"red traffic", map[string]string{"alertname": "RemedyServiceTrafficDrop", "service": "checkout", "namespace": "astro"}, KindTrafficDrop, "astro", "checkout"},
		{"consumer lag", map[string]string{"alertname": "RemedyConsumerLagGrowing", "consumergroup": "accounting", "namespace": "astro"}, KindConsumerLag, "astro", "accounting"},
		{"crashloop", map[string]string{"alertname": "KubePodCrashLooping", "namespace": "shop", "pod": "api-7d9f8b6c5d-x2x9z", "container": "app"}, KindCrashLoop, "shop", "api"},
		{"restarts growing", map[string]string{"alertname": "KubeContainerRestartsGrowing", "namespace": "shop", "pod": "worker-7d9f8b6c5d-x2x9z", "container": "worker"}, KindCrashLoop, "shop", "worker"},
		{"oom killed", map[string]string{"alertname": "KubeContainerOOMKilled", "namespace": "shop", "pod": "worker-7d9f8b6c5d-x2x9z", "container": "worker"}, KindCrashLoop, "shop", "worker"},
		{"statefulset pod", map[string]string{"alertname": "KubePodNotReady", "namespace": "db", "pod": "pg-0"}, KindPodNotReady, "db", "pg-0"},
		{"watchdog", map[string]string{"alertname": "Watchdog", "severity": "none"}, "", "", ""},
		{"inhibitor", map[string]string{"alertname": "InfoInhibitor", "namespace": "x", "severity": "none"}, "", "", ""},
		{"ignored by instance", burn(map[string]string{"namespace": "other-team-prod"}), "", "", ""},
		{"unmapped", map[string]string{"alertname": "SomethingElse"}, "", "", ""},
	}
	for _, c := range cases {
		s, ok := m.Symptom("prometheus-alerts", c.labels, nil, time.Unix(0, 0), nil)
		if c.kind == "" {
			if ok {
				t.Errorf("%s: mapped to %s", c.name, s.Kind)
			}
			continue
		}
		if !ok || s.Kind != c.kind || s.Target.Namespace != c.ns || s.Target.Name != c.nm {
			t.Errorf("%s: got ok=%v kind=%s target=%+v", c.name, ok, s.Kind, s.Target)
		}
	}
	// every burn window of one SLO is one incident; two failed runs of one CronJob are one incident
	a, _ := m.Symptom("p", burn(map[string]string{"long": "6h", "short": "30m"}), nil, time.Unix(0, 0), nil)
	b, _ := m.Symptom("p", burn(nil), nil, time.Unix(0, 0), nil)
	j1, _ := m.Symptom("p", map[string]string{"alertname": "KubeJobFailed", "namespace": "backup", "job_name": "offsite-backup-1"}, nil, time.Unix(0, 0), nil)
	j2, _ := m.Symptom("p", map[string]string{"alertname": "KubeJobFailed", "namespace": "backup", "job_name": "offsite-backup-2"}, nil, time.Unix(0, 0), nil)
	if a.Fingerprint != b.Fingerprint || j1.Fingerprint != j2.Fingerprint {
		t.Fatal("one problem split over several fingerprints")
	}
	if _, err := NewMapper(MappingConfig{Presets: []string{"nope"}}); err == nil {
		t.Fatal("unknown preset accepted")
	}
	if _, err := NewMapper(MappingConfig{Rules: []AlertRule{{Alert: "X", Kind: "k", NamePattern: "no-group"}}}); err == nil {
		t.Fatal("name_pattern without a capture group accepted")
	}
	if _, err := NewMapper(MappingConfig{Rules: []AlertRule{{Alert: "X"}}}); err == nil {
		t.Fatal("rule without kind or ignore accepted")
	}
}
