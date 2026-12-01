package alerts

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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

func TestSlackRetriesAKeyWhosePostFailed(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	s := NewSlack(srv.URL)
	if _, err := s.Post(context.Background(), "a", "x"); err == nil {
		t.Fatal("a 500 must be an error")
	}
	if sent, err := s.Post(context.Background(), "a", "x"); !sent || err != nil {
		t.Fatalf("retry sent=%v err=%v", sent, err)
	}
}

func TestNilSlackDoesNothing(t *testing.T) {
	var s *Slack = NewSlack("")
	if sent, err := s.Post(context.Background(), "a", "x"); sent || err != nil {
		t.Fatalf("sent=%v err=%v", sent, err)
	}
}
