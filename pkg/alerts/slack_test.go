package alerts

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/depwatch/depwatchtest"
)

func TestSlackPostsOncePerKeyPerWindow(t *testing.T) {
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(raw, &body)
		texts = append(texts, body["text"])
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s := NewSlack(srv.URL)
	s.Now = func() time.Time { return now }

	for _, key := range []string{"a", "a", "b"} {
		if _, err := s.Post(context.Background(), key, "failed "+key); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(25 * time.Hour)
	if sent, _ := s.Post(context.Background(), "a", "failed a again"); !sent {
		t.Fatal("a key past its window must post again")
	}
	if len(texts) != 3 || texts[0] != "failed a" || texts[1] != "failed b" || texts[2] != "failed a again" {
		t.Fatalf("texts = %q", texts)
	}
}

func TestSlackRetriesATransientFailureWithinOnePost(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	s := NewSlack(srv.URL)
	s.Backoff = time.Millisecond
	if sent, err := s.Post(context.Background(), "a", "x"); !sent || err != nil {
		t.Fatalf("sent=%v err=%v after one 500", sent, err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestSlackRetriesAKeyWhosePostFailed(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls <= 3 {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	s := NewSlack(srv.URL)
	s.Backoff = time.Millisecond
	if _, err := s.Post(context.Background(), "a", "x"); err == nil {
		t.Fatal("three 502s must be an error")
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3 attempts", calls)
	}
	if sent, err := s.Post(context.Background(), "a", "x"); !sent || err != nil {
		t.Fatalf("next post sent=%v err=%v", sent, err)
	}
}

func TestSlackDoesNotRetryAClientError(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	s := NewSlack(srv.URL)
	s.Backoff = time.Millisecond
	if _, err := s.Post(context.Background(), "a", "x"); err == nil || calls != 1 {
		t.Fatalf("err=%v calls=%d, want an error after one call", err, calls)
	}
}

func TestNilSlackDoesNothing(t *testing.T) {
	var s *Slack = NewSlack("")
	if sent, err := s.Post(context.Background(), "a", "x"); sent || err != nil {
		t.Fatalf("sent=%v err=%v", sent, err)
	}
}

func TestSlackErrorsDoNotLeakTheWebhookURL(t *testing.T) {
	s := NewSlack("http://127.0.0.1:1/services/T000/B000/secret-token")
	s.Backoff = time.Millisecond
	_, err := s.Post(context.Background(), "a", "x")
	if err == nil {
		t.Fatal("an unreachable webhook must be an error")
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("error leaks the webhook URL: %v", err)
	}
}

func TestSlackPostOutcomeIsCountedOncePerPost(t *testing.T) {
	w := depwatchtest.Install(t)
	status := http.StatusBadGateway
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(status) }))
	defer srv.Close()
	s := NewSlack(srv.URL)
	s.Backoff = time.Millisecond
	if sent, err := s.Post(context.Background(), "a", "text"); sent || err == nil {
		t.Fatalf("sent=%t err=%v", sent, err)
	}
	status = http.StatusOK
	if sent, err := s.Post(context.Background(), "a", "text"); !sent || err != nil {
		t.Fatalf("sent=%t err=%v", sent, err)
	}
	if sent, _ := s.Post(context.Background(), "a", "text"); sent {
		t.Fatal("a deduped post went out")
	}
	got := depwatchtest.Stats(w, depwatch.Slack)
	if got.Calls != 2 || got.Failures != 1 || depwatchtest.Codes(w, depwatch.Slack) != "http_5xx 1" {
		t.Fatalf("slack = %+v", got)
	}
}
