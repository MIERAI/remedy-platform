package intake

import (
	"context"
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// ReviewKind: the symptom kind of a periodic review (no alert behind it).
const ReviewKind = "review"

// APILister: factory APIs that answered 同时抢 = 是 (bucketed). Implemented by context/factorymanifest.
type APILister interface {
	ConcurrentAPIs(ctx context.Context) ([]contract.Target, error)
}

// Review emits one `review` symptom per bucketed factory API every Every (default 30 days): is the
// skew that justified 同时抢 = 是 still there, or could the API go back to one row (docs/design/hotspots.md
// §8)? The fingerprint includes the period, so each period opens a new incident; within a period the
// symptom is the same (dedupe).
type Review struct {
	APIs  APILister
	Every time.Duration
}

func (r *Review) Name() string   { return "review" }
func (r *Review) Complete() bool { return false } // a review does not "go away"

func (r *Review) every() time.Duration {
	if r.Every <= 0 {
		return 30 * 24 * time.Hour
	}
	return r.Every
}

func (r *Review) Scan(ctx context.Context, now time.Time) ([]contract.Symptom, error) {
	ts, err := r.APIs.ConcurrentAPIs(ctx)
	if err != nil {
		return nil, err
	}
	every := r.every()
	period := now.UTC().Unix() / int64(every/time.Second)
	start := time.Unix(period*int64(every/time.Second), 0).UTC()
	var out []contract.Symptom
	for _, t := range ts {
		fp := Fingerprint(fmt.Sprintf("review@%d", period), t)
		out = append(out, contract.Symptom{
			Schema:      contract.SchemaSymptom,
			ID:          SymptomID(fp, start),
			Fingerprint: fp,
			Kind:        ReviewKind,
			Target:      t,
			Source:      "scan",
			StartsAt:    start,
			Summary:     fmt.Sprintf("定期复查: %s 的设计书是 同时抢: 是(分桶),确认偏斜还在", t.API),
			Labels:      map[string]string{"review": "concurrent", "period": start.Format("2006-01-02")},
		})
	}
	sortSymptoms(out)
	return out, nil
}
