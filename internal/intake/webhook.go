package intake

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Webhook: POST /alertmanager with Alertmanager's standard webhook payload (version 4). Each alert a rule
// maps becomes a symptom; resolved alerts carry EndsAt. Symptoms go to Sink.
type Webhook struct {
	Mapper *Mapper
	Sink   func(ctx context.Context, ss []contract.Symptom) error
	Log    *slog.Logger
	// DeadLetters: optional (switch dead_letter; nil = off): unparseable / too-large pushes and unmapped alerts.
	DeadLetters *DeadLetters
}

// AlertmanagerPayload: the fields of the webhook body this handler uses.
type AlertmanagerPayload struct {
	Version  string              `json:"version"`
	Status   string              `json:"status"`
	Receiver string              `json:"receiver"`
	Alerts   []AlertmanagerAlert `json:"alerts"`
}

type AlertmanagerAlert struct {
	Status       string            `json:"status"` // firing | resolved
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
	Fingerprint  string            `json:"fingerprint"`
}

const maxWebhookBody = 4 << 20

// Symptoms maps a payload (exported for tests and for replaying captured payloads).
func (w *Webhook) Symptoms(p AlertmanagerPayload) []contract.Symptom {
	var out []contract.Symptom
	for _, a := range p.Alerts {
		var ends *time.Time
		if a.Status == "resolved" && !a.EndsAt.IsZero() {
			e := a.EndsAt.UTC()
			ends = &e
		}
		start := a.StartsAt
		if start.IsZero() {
			start = time.Now().UTC().Truncate(time.Second)
		}
		s, ok := w.Mapper.Symptom("alertmanager", a.Labels, a.Annotations, start, ends)
		if ok {
			out = append(out, s)
		} else if w.DeadLetters != nil && ends == nil && w.Mapper.Unmapped(a.Labels) {
			w.DeadLetters.Unmapped("alertmanager", a.Labels, start)
		}
	}
	return out
}

func (w *Webhook) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		rw.Header().Set("Allow", http.MethodPost)
		http.Error(rw, "POST only", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil || len(body) > maxWebhookBody {
		w.DeadLetters.Dropped(ReasonTooLarge, body, err) // nil-safe
		http.Error(rw, "body too large or unreadable", http.StatusRequestEntityTooLarge)
		return
	}
	var p AlertmanagerPayload
	if err := json.Unmarshal(body, &p); err != nil {
		w.DeadLetters.Dropped(ReasonUnparseable, body, err) // nil-safe
		http.Error(rw, "not an Alertmanager webhook payload", http.StatusBadRequest)
		return
	}
	ss := w.Symptoms(p)
	if len(ss) > 0 && w.Sink != nil {
		if err := w.Sink(r.Context(), ss); err != nil {
			if w.Log != nil {
				w.Log.Error("webhook sink", "err", err)
			}
			// 5xx: Alertmanager retries
			http.Error(rw, "could not accept symptoms", http.StatusServiceUnavailable)
			return
		}
	}
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(map[string]int{"accepted": len(ss), "alerts": len(p.Alerts)})
}
