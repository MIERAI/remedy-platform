package prometheus

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// AlertRule: one alerting rule as GET /api/v1/rules?type=alert reports it.
type AlertRule struct {
	Group       string            `json:"-"`
	Name        string            `json:"name"`
	Query       string            `json:"query"`
	Duration    float64           `json:"duration"` // the rule's `for`, seconds
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
}

// AlertRules lists the alerting rules Prometheus evaluates (read-only GET; the rule expressions are
// what an alert actually means — the AI diagnoser otherwise only sees the alert's labels).
func (s *Source) AlertRules(ctx context.Context) ([]AlertRule, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+"/api/v1/rules?type=alert", nil)
	if err != nil {
		return nil, err
	}
	for k, vs := range s.header {
		req.Header[k] = vs
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("prometheus %s: %w", s.name, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("prometheus %s: read: %w", s.name, err)
	}
	var r apiResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("prometheus %s: HTTP %d, not an API response", s.name, resp.StatusCode)
	}
	if r.Status != "success" {
		return nil, fmt.Errorf("prometheus %s: %s: %s", s.name, r.ErrorType, r.Error)
	}
	var d struct {
		Groups []struct {
			Name  string `json:"name"`
			Rules []struct {
				AlertRule
				Type string `json:"type"`
			} `json:"rules"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(r.Data, &d); err != nil {
		return nil, fmt.Errorf("prometheus %s: decode rules: %w", s.name, err)
	}
	var out []AlertRule
	for _, g := range d.Groups {
		for _, rr := range g.Rules {
			if rr.Type != "" && rr.Type != "alerting" {
				continue
			}
			a := rr.AlertRule
			a.Group = g.Name
			out = append(out, a)
		}
	}
	return out, nil
}

// For: the rule's `for` as a duration.
func (a AlertRule) For() time.Duration { return time.Duration(a.Duration * float64(time.Second)) }
