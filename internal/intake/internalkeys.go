package intake

// Platform-internal keys are written only by the platform. An alert's labels and annotations are external input
// (whoever writes the alerting rule, or posts to the webhook, chooses them), so when an alert becomes a symptom, before
// it reaches the store or a rule:
//   - an annotation key with the prefix "remedy." (remedy.held_by, remedy.dead_letter, remedy.eval_at, ...) is
//     dropped — remedy_intake_internal_annotations_dropped_total{key};
//   - a label key with the prefix "remedy_" (the context providers' facts: remedy_change_image, remedy_load_ratio,
//     remedy_k8s_*, ... — rules match on them, symptom and target labels merged) is dropped —
//     remedy_intake_internal_labels_dropped_total{key}.
//
// Each key is logged once. A symptom handed in by the operator (`remedy once --symptom`, Server.Accept) is not alert
// input and keeps its keys.

import (
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
)

// InternalPrefix: the key prefix of the platform's own annotations.
const InternalPrefix = "remedy."

// InternalLabelPrefix: the key prefix of the platform's own labels (facts the context providers write).
const InternalLabelPrefix = "remedy_"

// internalKeysMax: the distinct key names counted one by one (per kind); the rest under "_other".
const internalKeysMax = 50

// droppedKeys: the counts of one kind of dropped key.
type droppedKeys struct {
	what, metric string
	mu           sync.Mutex
	n            map[string]int64
}

var (
	droppedAnnotations = &droppedKeys{what: "annotation", metric: "remedy_intake_internal_annotations_dropped_total", n: map[string]int64{}}
	droppedLabels      = &droppedKeys{what: "label", metric: "remedy_intake_internal_labels_dropped_total", n: map[string]int64{}}
)

// external: annotations without the platform's keys (see without).
func external(annotations map[string]string) map[string]string {
	return without(annotations, InternalPrefix, droppedAnnotations)
}

// externalLabels: labels without the platform's keys (see without).
func externalLabels(labels map[string]string) map[string]string {
	return without(labels, InternalLabelPrefix, droppedLabels)
}

// without: m without the keys that start with prefix, counted in d. The map itself when it has none (nothing changes,
// nothing is copied); otherwise a copy.
func without(m map[string]string, prefix string, d *droppedKeys) map[string]string {
	n := 0
	for k := range m {
		if strings.HasPrefix(k, prefix) {
			n++
		}
	}
	if n == 0 {
		return m
	}
	out := make(map[string]string, len(m)-n)
	for k, v := range m {
		if !strings.HasPrefix(k, prefix) {
			out[k] = v
			continue
		}
		name := k
		d.mu.Lock()
		if _, seen := d.n[name]; !seen && len(d.n) >= internalKeysMax {
			name = "_other"
		}
		first := d.n[name] == 0
		d.n[name]++
		d.mu.Unlock()
		if first {
			slog.Warn("intake: an alert "+d.what+" with the platform's internal prefix was dropped (logged once per key)", "key", name)
		}
	}
	return out
}

func (d *droppedKeys) write(b *strings.Builder) {
	d.mu.Lock()
	defer d.mu.Unlock()
	keys := make([]string, 0, len(d.n))
	for k := range d.n {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(b, "# HELP %s Alert %ss with the platform's internal prefix dropped at intake.\n# TYPE %s counter\n", d.metric, d.what, d.metric)
	for _, k := range keys {
		fmt.Fprintf(b, "%s{key=%q} %d\n", d.metric, k, d.n[k])
	}
}

// WriteInternalAnnotationMetrics: the dropped internal annotation and label keys in the Prometheus text format.
func WriteInternalAnnotationMetrics(w io.Writer) error {
	var b strings.Builder
	droppedAnnotations.write(&b)
	droppedLabels.write(&b)
	_, err := io.WriteString(w, b.String())
	return err
}
