// Package modelbench measures an OpenAI-compatible chat endpoint: time to first token, generation speed, long-input
// behaviour, which switch (if any) turns reasoning off, behaviour under a few parallel requests, and a prompt-caching
// hint. It is the single tool for what used to be hand-written probes. The API key is read from an environment variable
// named by the caller; it is only ever sent as a bearer token and is redacted from everything that is reported.
package modelbench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// minRateTokens is the fewest completion tokens for which a generation rate is reported.
const minRateTokens = 8

// Client talks to one endpoint.
type Client struct {
	HTTP    *http.Client
	URL     string // full chat completions URL
	Model   string
	key     string
	Timeout time.Duration
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ChatURL turns a base URL into the chat completions URL. A base that already carries a version segment
// (".../v1") gets "/chat/completions"; a bare host gets "/v1/chat/completions".
func ChatURL(base string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("invalid base URL (want http(s)://host[/path])")
	}
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	p := strings.TrimRight(u.Path, "/")
	switch {
	case strings.HasSuffix(p, "/chat/completions"):
	case strings.Contains(p+"/", "/v1/") || strings.Contains(p+"/", "/v4/"):
		p += "/chat/completions"
	default:
		p += "/v1/chat/completions"
	}
	u.Path = p
	return u.String(), nil
}

// NewClient builds a client. keyEnv is the NAME of an environment variable holding the API key ("" = no auth);
// getenv looks it up (os.Getenv in production). The key never appears in an error message unless the name is
// plainly an upper-case variable name.
func NewClient(base, model, keyEnv string, getenv func(string) string, timeout time.Duration) (*Client, error) {
	u, err := ChatURL(base)
	if err != nil {
		return nil, err
	}
	c := &Client{HTTP: &http.Client{}, URL: u, Model: model, Timeout: timeout}
	if keyEnv != "" {
		if !envName.MatchString(keyEnv) {
			return nil, fmt.Errorf("--key-env takes the NAME of an environment variable, not the key itself")
		}
		c.key = getenv(keyEnv)
		if c.key == "" {
			return nil, fmt.Errorf("environment variable %s is empty or not set", keyEnv)
		}
	}
	return c, nil
}

// Redact removes the API key from s.
func (c *Client) Redact(s string) string {
	if c.key != "" {
		s = strings.ReplaceAll(s, c.key, "***")
	}
	return s
}

// Endpoint returns the chat URL without credentials or query, safe to print.
func (c *Client) Endpoint() string { return c.URL }

// Request is one chat call.
type Request struct {
	Prompt    string
	MaxTokens int
	Extra     map[string]any // switches merged into the body (e.g. reasoning_effort)
}

// Result is what one streamed call produced.
type Result struct {
	Status        int           `json:"status"`
	Err           string        `json:"err,omitempty"`
	RetryAfter    string        `json:"retry_after,omitempty"`
	TTFT          time.Duration `json:"ttft_ns"`           // to the first reasoning or content delta
	TTFC          time.Duration `json:"ttfc_ns"`           // to the first content delta
	Total         time.Duration `json:"total_ns"`          // whole call
	PromptTokens  int           `json:"prompt_tokens"`     // from usage, else estimated
	CompTokens    int           `json:"completion_tokens"` // from usage, else counted deltas
	ReasonTokens  int           `json:"reasoning_tokens"`  // from usage details, else 0
	CachedTokens  int           `json:"cached_tokens"`
	FromUsage     bool          `json:"from_usage"` // usage block was present
	HasDetails    bool          `json:"has_reasoning_details"`
	SawReasoning  bool          `json:"saw_reasoning_delta"` // reasoning_content / reasoning deltas were streamed
	TokensPerSec  float64       `json:"tokens_per_sec"`      // completion tokens over the time after the first token
	Truncated     bool          `json:"truncated,omitempty"` // finish_reason=length
	ReasoningText int           `json:"-"`
}

// OK reports a successful 2xx call that produced a token.
func (r Result) OK() bool { return r.Status/100 == 2 && r.Err == "" && r.TTFT > 0 }

// Do sends one streaming request.
func (c *Client) Do(ctx context.Context, rq Request, estPrompt int) Result {
	var res Result
	body := map[string]any{
		"model":          c.Model,
		"messages":       []any{map[string]any{"role": "user", "content": rq.Prompt}},
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
		"temperature":    0.2,
	}
	if rq.MaxTokens > 0 {
		body["max_tokens"] = rq.MaxTokens
	}
	for k, v := range rq.Extra {
		body[k] = v
	}
	raw, _ := json.Marshal(body)
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(raw))
	if err != nil {
		res.Err = c.Redact(err.Error())
		return res
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	t0 := time.Now()
	resp, err := c.HTTP.Do(req)
	if err != nil {
		res.Err = c.Redact(err.Error())
		res.Total = time.Since(t0)
		return res
	}
	defer resp.Body.Close()
	res.Status = resp.StatusCode
	res.RetryAfter = resp.Header.Get("Retry-After")
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		res.Err = c.Redact(strings.Join(strings.Fields(string(b)), " "))
		res.Total = time.Since(t0)
		return res
	}
	res.PromptTokens = estPrompt
	var deltas int
	var tFirst time.Time
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var ch struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					Reasoning string `json:"reasoning_content"`
					Reason2   string `json:"reasoning"`
				} `json:"delta"`
				Finish string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				Prompt  int `json:"prompt_tokens"`
				Comp    int `json:"completion_tokens"`
				CompDet *struct {
					Reasoning int `json:"reasoning_tokens"`
				} `json:"completion_tokens_details"`
				PromptDet *struct {
					Cached int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &ch) != nil {
			continue
		}
		for _, c0 := range ch.Choices {
			rs := c0.Delta.Reasoning + c0.Delta.Reason2
			if rs != "" || strings.Contains(c0.Delta.Content, "<think") {
				res.SawReasoning = true // reasoning_content / reasoning field, or an inline <think> block
			}
			if rs != "" || c0.Delta.Content != "" {
				now := time.Now()
				if tFirst.IsZero() {
					tFirst = now
					res.TTFT = now.Sub(t0)
				}
				deltas++
				if c0.Delta.Content != "" && res.TTFC == 0 {
					res.TTFC = now.Sub(t0)
				}
			}
			if c0.Finish == "length" {
				res.Truncated = true
			}
		}
		if ch.Usage != nil {
			res.FromUsage = true
			res.PromptTokens = ch.Usage.Prompt
			res.CompTokens = ch.Usage.Comp
			if ch.Usage.CompDet != nil {
				res.HasDetails = true
				res.ReasonTokens = ch.Usage.CompDet.Reasoning
			}
			if ch.Usage.PromptDet != nil {
				res.CachedTokens = ch.Usage.PromptDet.Cached
			}
		}
	}
	end := time.Now()
	res.Total = end.Sub(t0)
	if err := sc.Err(); err != nil {
		res.Err = c.Redact(err.Error())
	}
	if !res.FromUsage {
		res.CompTokens = deltas // one delta is about one token on llama.cpp-style servers; a lower bound elsewhere
	}
	// Too few tokens make the rate meaningless (a long-input probe asks for a one-number answer).
	if !tFirst.IsZero() && res.CompTokens >= minRateTokens {
		if span := end.Sub(tFirst).Seconds(); span > 0 {
			res.TokensPerSec = float64(res.CompTokens-1) / span
		}
	}
	return res
}
