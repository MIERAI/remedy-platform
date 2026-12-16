package intake

// Platform-internal marks are written only by the platform. An alert's annotations are external input (whoever writes
// the alerting rule, or posts to the webhook, chooses them): an annotation key with the platform's prefix ("remedy.",
// e.g. remedy.held_by, remedy.dead_letter, remedy.eval_at) is dropped when the alert becomes a symptom, before it
// reaches the store, and counted (remedy_intake_internal_annotations_dropped_total{key}); each key is logged once.
// A symptom handed in by the operator (`remedy once --symptom`, Server.Accept) is not alert input and keeps its marks.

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

// internalKeysMax: the distinct key names counted one by one; the rest under "_other".
const internalKeysMax = 50

var (
	imu     sync.Mutex
	dropped = map[string]int64{}
)

// external: annotations without the platform's keys. The map itself when it has none (nothing changes, nothing is
// copied); otherwise a copy.
func external(annotations map[string]string) map[string]string {
	n := 0
	for k := range annotations {
		if strings.HasPrefix(k, InternalPrefix) {
			n++
		}
	}
	if n == 0 {
		return annotations
	}
	out := make(map[string]string, len(annotations)-n)
	for k, v := range annotations {
		if !strings.HasPrefix(k, InternalPrefix) {
			out[k] = v
			continue
		}
		name := k
		imu.Lock()
		if _, seen := dropped[name]; !seen && len(dropped) >= internalKeysMax {
			name = "_other"
		}
		first := dropped[name] == 0
		dropped[name]++
		imu.Unlock()
		if first {
			slog.Warn("intake: an alert annotation with the platform's internal prefix was dropped (logged once per key)", "key", name)
		}
	}
	return out
}

// WriteInternalAnnotationMetrics: the dropped internal annotation keys in the Prometheus text format.
func WriteInternalAnnotationMetrics(w io.Writer) error {
	imu.Lock()
	keys := make([]string, 0, len(dropped))
	for k := range dropped {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("# HELP remedy_intake_internal_annotations_dropped_total Alert annotations with the platform's internal prefix (remedy.) dropped at intake.\n" +
		"# TYPE remedy_intake_internal_annotations_dropped_total counter\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "remedy_intake_internal_annotations_dropped_total{key=%q} %d\n", k, dropped[k])
	}
	imu.Unlock()
	_, err := io.WriteString(w, b.String())
	return err
}
