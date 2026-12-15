// Package alerts posts operational alerts to a Slack incoming webhook.
package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"pr-review-server/pkg/depwatch"
)

// WebhookEnv names the Slack incoming webhook that receives alerts. Unset,
// alerts are only logged.
const WebhookEnv = "SLACK_ALERT_WEBHOOK_URL"

// Slack posts alerts to one incoming webhook, at most once per key per
// window, so a PR that fails on every poll alerts once a day.
type Slack struct {
	URL    string
	Client *http.Client
	Window time.Duration
	Now    func() time.Time
	// Backoff is the pause before the second attempt, doubled before the third.
	Backoff time.Duration

	mu   sync.Mutex
	sent map[string]time.Time
}

// NewSlack returns an alerter for url, or nil when url is empty.
func NewSlack(url string) *Slack {
	if strings.TrimSpace(url) == "" {
		return nil
	}
	return &Slack{URL: strings.TrimSpace(url), Client: &http.Client{Timeout: 10 * time.Second}, Window: 24 * time.Hour, Now: time.Now, Backoff: time.Second}
}

// Post sends text unless the same key was sent within the window. A nil
// alerter does nothing. It reports whether the message went out.
func (s *Slack) Post(ctx context.Context, key, text string) (bool, error) {
	if s == nil {
		return false, nil
	}
	now := s.Now()
	s.mu.Lock()
	if s.sent == nil {
		s.sent = map[string]time.Time{}
	}
	if at, ok := s.sent[key]; ok && now.Sub(at) < s.Window {
		s.mu.Unlock()
		return false, nil
	}
	s.sent[key] = now
	for k, at := range s.sent {
		if now.Sub(at) >= s.Window {
			delete(s.sent, k)
		}
	}
	s.mu.Unlock()

	body, _ := json.Marshal(map[string]string{"text": text})
	started := time.Now()
	var err error
	var code string
	for attempt, wait := 1, s.Backoff; ; attempt, wait = attempt+1, wait*2 {
		var retry bool
		if retry, code, err = s.send(ctx, body); err == nil {
			depwatch.Record(depwatch.Slack, "post", true, "", time.Since(started))
			return true, nil
		}
		if !retry || attempt == 3 {
			break
		}
		select {
		case <-ctx.Done():
			s.forget(key)
			return false, err
		case <-time.After(wait):
		}
	}
	if code != "" {
		depwatch.Record(depwatch.Slack, "post", false, code, time.Since(started))
	}
	s.forget(key)
	return false, err
}

// send makes one webhook request and reports whether a failure is worth
// retrying (a transport error or a 5xx) and its depwatch code, which is
// empty for a cancelled request.
func (s *Slack) send(ctx context.Context, body []byte) (bool, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return false, depwatch.CodeOther, errors.New("slack webhook: invalid request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.Client.Do(req)
	if err != nil {
		code, _ := depwatch.ErrCode(err)
		// The URL carries the webhook secret, so drop it from the error.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return ctx.Err() == nil, code, fmt.Errorf("slack webhook: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		_, code := depwatch.HTTPCode(resp.StatusCode)
		if code == "" {
			code = depwatch.CodeOther
		}
		return resp.StatusCode >= 500, code, fmt.Errorf("slack webhook: status %d", resp.StatusCode)
	}
	return false, "", nil
}

// forget lets a failed post retry on the next failure.
func (s *Slack) forget(key string) {
	s.mu.Lock()
	delete(s.sent, key)
	s.mu.Unlock()
}
