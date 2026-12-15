package jev

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/depwatch/depwatchtest"
)

func TestNew_WithoutAKeyIsNil(t *testing.T) {
	if New(Config{}) != nil {
		t.Fatal("a client without a key must be nil")
	}
}

func TestAsk_RetriesARateLimitAndScrubsCredentialsFromState(t *testing.T) {
	calls := 0
	var sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		if calls == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		b, _ := io.ReadAll(r.Body)
		sent = string(b)
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{"same": map[string]any{"type": "noul", "noul": 0.9}}})
	}))
	defer srv.Close()
	c := New(Config{APIKey: "fixture", Endpoint: srv.URL})
	got, err := c.Ask(context.Background(), map[string]string{"reply": "token = ghp_" + strings.Repeat("a", 30)}, map[string]Question{"same": Noul("Same?", "yes", "no")})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || got["same"].Noul != 0.9 {
		t.Fatalf("calls=%d answers=%+v", calls, got)
	}
	if strings.Contains(sent, "ghp_") || !strings.Contains(sent, "[redacted]") || !strings.Contains(sent, `"model":"jev-latest"`) {
		t.Fatalf("request body = %s", sent)
	}
}

func TestAsk_FailsOnAMissingAnswerAndOnARejectionItCannotRetry(t *testing.T) {
	status := http.StatusOK
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"answers":{}}`))
	}))
	defer srv.Close()
	c := New(Config{APIKey: "fixture", Endpoint: srv.URL})
	q := map[string]Question{"kind": Choice("Which?", map[string]string{"a": "A", "b": "B"})}
	if _, err := c.Ask(context.Background(), map[string]string{}, q); err == nil || !strings.Contains(err.Error(), "missing answer kind") {
		t.Fatalf("err = %v", err)
	}
	status, calls = http.StatusBadRequest, 0
	if _, err := c.Ask(context.Background(), map[string]string{}, q); err == nil || calls != 1 {
		t.Fatalf("a 400 is not retried: err=%v calls=%d", err, calls)
	}
}

func TestScrub_RedactsCredentialsInEveryString(t *testing.T) {
	in := map[string]any{"code": "token = \"ghp_" + strings.Repeat("a", 30) + "\"\nkey: AKIA" + strings.Repeat("B", 16), "nested": []any{"password=supersecretvalue1"}}
	out, _ := json.Marshal(Scrub(in))
	text := string(out)
	if strings.Contains(text, "ghp_") || strings.Contains(text, "AKIA") || strings.Contains(text, "supersecretvalue1") || !strings.Contains(text, "[redacted]") {
		t.Fatalf("credentials survived scrubbing: %s", text)
	}
}

func TestScrub_KeepsTheFieldOrderOfTheState(t *testing.T) {
	state := struct {
		Finding string `json:"finding"`
		Reply   string `json:"author_reply"`
		Count   int    `json:"count"`
	}{"z first", "a second", 3}
	if got := string(Scrub(state)); got != `{"finding":"z first","author_reply":"a second","count":3}` {
		t.Fatalf("state = %s", got)
	}
}

func TestAsk_CountsEveryHTTPAttempt(t *testing.T) {
	w := depwatchtest.Install(t)
	failing := 2
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		if failing > 0 {
			failing--
			rw.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{"answers": map[string]any{"same": map[string]any{"type": "noul", "noul": 0.9}}})
	}))
	defer srv.Close()
	c := New(Config{APIKey: "fixture", Endpoint: srv.URL})
	questions := map[string]Question{"same": Noul("Same?", "yes", "no")}
	if _, err := c.Ask(context.Background(), "state", questions); err != nil {
		t.Fatal(err)
	}
	if s := depwatchtest.Stats(w, depwatch.Jev); s.Calls != 3 || s.Failures != 2 || depwatchtest.Codes(w, depwatch.Jev) != "http_429 2" {
		t.Fatalf("jev after two failed attempts and a success = %+v", s)
	}
	if _, err := c.Ask(context.Background(), "state", map[string]Question{"other": Noul("Other?", "yes", "no")}); err == nil {
		t.Fatal("a missing answer succeeded")
	}
	if s := depwatchtest.Stats(w, depwatch.Jev); s.Calls != 4 || s.Failures != 3 || depwatchtest.Codes(w, depwatch.Jev) != "http_429 2, bad_response 1" {
		t.Fatalf("jev = %+v", s)
	}
}
