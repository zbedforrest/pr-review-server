// Package jev asks TypeSafe's Jev decision model, through OpenRouter's System
// One endpoint, questions about text the caller already holds. Jev returns
// probabilities, not prose, and cannot read a repository.
package jev

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"pr-review-server/pkg/depwatch"
)

const (
	DefaultEndpoint = "https://openrouter.ai/api/v1/systemone"
	DefaultModel    = "jev-latest"

	attemptTimeout = 10 * time.Second
	maxAttempts    = 3
	maxResponse    = 1 << 20
)

type Config struct {
	APIKey   string
	Model    string
	Endpoint string
	HTTP     *http.Client
}

type Client struct{ cfg Config }

// New returns nil without an API key, so a caller keeps its own rules when
// Jev is not configured.
func New(cfg Config) *Client {
	if cfg.APIKey == "" {
		return nil
	}
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = DefaultEndpoint
	}
	if cfg.HTTP == nil {
		cfg.HTTP = http.DefaultClient
	}
	return &Client{cfg: cfg}
}

type Question struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
	Criteria     any    `json:"criteria"`
}

// Noul asks for the probability that something is true.
func Noul(instructions, whenTrue, whenFalse string) Question {
	return Question{Type: "noul", Instructions: instructions, Criteria: map[string]string{"true": whenTrue, "false": whenFalse}}
}

// Score asks for a position on an ordered scale, lowest level first.
func Score(instructions string, levels ...string) Question {
	return Question{Type: "score", Instructions: instructions, Criteria: levels}
}

// Choice asks which named option fits.
func Choice(instructions string, options map[string]string) Question {
	return Question{Type: "choice", Instructions: instructions, Criteria: options}
}

type Answer struct {
	Type          string             `json:"type"`
	Noul          float64            `json:"noul"`
	Score         float64            `json:"score"`
	Choice        string             `json:"choice"`
	Probabilities map[string]float64 `json:"probabilities"`
	Confidence    float64            `json:"confidence"`
}

// Ask sends state and questions and returns one answer per question. State
// is scrubbed of credential-shaped strings first and keeps its field order. Rejections that carry no
// usage are retried; anything else is the caller's cue to fall back.
func (c *Client) Ask(ctx context.Context, state any, questions map[string]Question) (map[string]Answer, error) {
	scrubbed := Scrub(state)
	if scrubbed == nil {
		return nil, fmt.Errorf("could not prepare Jev state")
	}
	body, err := json.Marshal(map[string]any{"model": c.cfg.Model, "state": scrubbed, "questions": questions})
	if err != nil {
		return nil, err
	}
	var raw []byte
	var started time.Time
	for attempt := 1; ; attempt++ {
		var status int
		started = time.Now()
		raw, status, err = c.send(ctx, body)
		if err == nil && status == http.StatusOK {
			break
		}
		if err == nil {
			err = fmt.Errorf("Jev HTTP status %d", status)
		}
		record(started, status, err)
		if attempt >= maxAttempts || ctx.Err() != nil || !retryable(status) {
			return nil, err
		}
		select {
		case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	var reply struct {
		Answers map[string]Answer `json:"answers"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		err = fmt.Errorf("invalid Jev response: %w", err)
		record(started, http.StatusOK, err)
		return nil, err
	}
	for name := range questions {
		if _, ok := reply.Answers[name]; !ok {
			err := fmt.Errorf("Jev response missing answer %s", name)
			record(started, http.StatusOK, err)
			return nil, err
		}
	}
	record(started, http.StatusOK, nil)
	return reply.Answers, nil
}

// record counts one HTTP attempt of an Ask under the jev dependency. A
// cancelled attempt is not counted.
func record(started time.Time, status int, err error) {
	if err == nil {
		depwatch.Record(depwatch.Jev, "ask", true, "", time.Since(started))
		return
	}
	code := "bad_response"
	if ok, httpCode := depwatch.HTTPCode(status); status != 0 && status != http.StatusOK {
		code = httpCode
		if ok {
			code = depwatch.CodeHTTP4xx
		}
	} else if status == 0 {
		var counted bool
		if code, counted = depwatch.ErrCode(err); !counted {
			return
		}
	}
	depwatch.Record(depwatch.Jev, "ask", false, code, time.Since(started))
}

func retryable(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == 529
}

func (c *Client) send(ctx context.Context, body []byte) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, attemptTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	client := *c.cfg.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	return raw, resp.StatusCode, err
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`),
	regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\b(ghp|gho|ghu|ghs|ghr|github_pat)_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}\b`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}\b`),
	regexp.MustCompile(`(?i)\b(password|passwd|secret|api[_-]?key|token)\b(\s*[:=]\s*)["']?[^\s"']{8,}`),
}

// Scrub returns v as JSON with credential-shaped strings redacted in every
// string value; Jev's terms forbid submitting credentials. Field order is
// kept as v marshals it, because Jev's answers shift with the order of its
// input: put the subject first and the text being judged after it. It
// returns nil for a value that does not marshal.
func Scrub(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var out bytes.Buffer
	if scrubNext(dec, &out) != nil {
		return nil
	}
	return out.Bytes()
}

func scrubNext(dec *json.Decoder, out *bytes.Buffer) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		out.WriteByte(byte(t))
		for i := 0; dec.More(); i++ {
			if i > 0 {
				out.WriteByte(',')
			}
			if t == '{' {
				key, err := dec.Token()
				if err != nil {
					return err
				}
				writeJSON(out, key)
				out.WriteByte(':')
			}
			if err := scrubNext(dec, out); err != nil {
				return err
			}
		}
		end, err := dec.Token()
		if err != nil {
			return err
		}
		out.WriteByte(byte(end.(json.Delim)))
	case string:
		writeJSON(out, redact(t))
	default:
		writeJSON(out, t)
	}
	return nil
}

func writeJSON(out *bytes.Buffer, v any) {
	b, _ := json.Marshal(v)
	out.Write(b)
}

func redact(s string) string {
	for _, p := range secretPatterns {
		s = p.ReplaceAllStringFunc(s, func(m string) string {
			if sub := p.FindStringSubmatch(m); len(sub) == 4 {
				return sub[1] + sub[2] + "[redacted]"
			}
			return "[redacted]"
		})
	}
	return s
}
