package prometheus

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ErrBadData: the query did not parse (Prometheus errorType bad_data). The AI diagnoser does not count it.
const errorTypeBadData = "bad_data"

// IsParseError: err is Prometheus refusing the expression itself (bad_data / parse error), not a failure of the query.
func IsParseError(err error) bool {
	if err == nil {
		return false
	}
	m := err.Error()
	return strings.Contains(m, ": "+errorTypeBadData+":") || strings.Contains(m, "parse error")
}

// LabelSets: the label keys of the series a selector matches over [at-window, at], with up to maxValues values per
// key (read-only GET /api/v1/series; at most limit series read). For the AI diagnoser: the labels that really exist.
func (s *Source) LabelSets(ctx context.Context, selector string, at time.Time, window time.Duration, limit, maxValues int) (map[string][]string, int, error) {
	if at.IsZero() {
		at = time.Now()
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	v := url.Values{"match[]": {selector}, "start": {strconv.FormatInt(at.Add(-window).Unix(), 10)},
		"end": {strconv.FormatInt(at.Unix(), 10)}, "limit": {strconv.Itoa(limit)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+"/api/v1/series?"+v.Encode(), nil)
	if err != nil {
		return nil, 0, err
	}
	for k, vs := range s.header {
		req.Header[k] = vs
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("prometheus %s: %w", s.name, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, 0, err
	}
	var r struct {
		Status    string              `json:"status"`
		Data      []map[string]string `json:"data"`
		ErrorType string              `json:"errorType"`
		Error     string              `json:"error"`
	}
	if err := json.Unmarshal(body, &r); err != nil || r.Status != "success" {
		return nil, 0, fmt.Errorf("prometheus %s: series: %s %s", s.name, r.ErrorType, r.Error)
	}
	vals := map[string]map[string]bool{}
	for i, m := range r.Data {
		if limit > 0 && i >= limit {
			break
		}
		for k, x := range m {
			if k == "__name__" {
				continue
			}
			if vals[k] == nil {
				vals[k] = map[string]bool{}
			}
			vals[k][x] = true
		}
	}
	out := map[string][]string{}
	for k, set := range vals {
		var xs []string
		for x := range set {
			xs = append(xs, x)
		}
		sort.Strings(xs)
		if maxValues > 0 && len(xs) > maxValues {
			xs = append(xs[:maxValues], fmt.Sprintf("… %d more", len(xs)-maxValues))
		}
		out[k] = xs
	}
	return out, len(r.Data), nil
}
