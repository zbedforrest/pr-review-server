package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/depwatch/depwatchtest"
)

func TestStructuredCallCountsEveryAttemptUnderItsDependency(t *testing.T) {
	w := depwatchtest.Install(t)
	structuredBackoff = []time.Duration{time.Millisecond}
	var failing []int
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		if len(failing) > 0 {
			rw.WriteHeader(failing[0])
			failing = failing[1:]
			return
		}
		_, _ = io.WriteString(rw, `{"choices":[{"message":{"content":"{}"}}]}`)
	}))
	defer srv.Close()
	req := StructuredRequest{User: "u", SchemaName: "s", Schema: json.RawMessage(`{}`)}

	merge := NewOpenRouterClient("key", srv.URL, "vendor/model", false).For(depwatch.OpenRouterMerge)
	failing = []int{http.StatusTooManyRequests, http.StatusBadGateway}
	if _, call, err := merge.CompleteStructured(context.Background(), req); err != nil || call.Attempts != 3 {
		t.Fatalf("err=%v attempts=%d", err, call.Attempts)
	}
	if s := depwatchtest.Stats(w, depwatch.OpenRouterMerge); s.Calls != 3 || s.Failures != 2 || depwatchtest.Codes(w, depwatch.OpenRouterMerge) != "http_429 1, http_5xx 1" {
		t.Fatalf("merge after two failed attempts and a success = %+v", s)
	}
	failing = []int{http.StatusBadRequest}
	if _, _, err := merge.CompleteStructured(context.Background(), req); err == nil {
		t.Fatal("a 400 succeeded")
	}
	if s := depwatchtest.Stats(w, depwatch.OpenRouterMerge); s.Calls != 4 || s.Failures != 3 {
		t.Fatalf("merge = %+v", s)
	}

	verify := NewOpenRouterClient("key", srv.URL, "vendor/model", false).For(depwatch.OpenRouterVerify)
	if _, _, err := verify.CompleteStructured(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := verify.CompleteStructured(ctx, req); err == nil {
		t.Fatal("a cancelled call succeeded")
	}
	if _, _, err := NewOpenRouterClient("key", srv.URL, "m", false).CompleteStructured(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if s := depwatchtest.Stats(w, depwatch.OpenRouterVerify); s.Calls != 1 || s.Failures != 0 {
		t.Fatalf("verify = %+v, a cancelled call must not count", s)
	}
	if got := len(w.Snapshot(time.Hour)); got != 2 {
		t.Fatalf("a client with no dependency was counted: %+v", w.Snapshot(time.Hour))
	}
}

func TestFirstPassChatIsCountedWithAProviderErrorInA200Body(t *testing.T) {
	w := depwatchtest.Install(t)
	body := `{"choices":[{"message":{"content":"ok"}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(rw, body) }))
	defer srv.Close()
	c := NewOpenRouterClient("key", srv.URL, "vendor/model", false)
	if _, _, _, _, err := c.GetReview("p"); err != nil {
		t.Fatal(err)
	}
	body = `{"error":{"code":429,"message":"provider is rate limited"}}`
	_, _, _, _, err := c.GetReview("p")
	if err == nil || err.Error() != "OpenRouter API error: provider is rate limited" {
		t.Fatalf("err = %v", err)
	}
	body = `{"error":{"message":"upstream gave up"}}`
	if _, _, _, _, err := c.GetReview("p"); err == nil {
		t.Fatal("an error body succeeded")
	}
	body = `not json`
	if _, _, _, _, err := c.GetReview("p"); err == nil {
		t.Fatal("a bad body succeeded")
	}
	s := depwatchtest.Stats(w, depwatch.OpenRouterFirstPass)
	if s.Calls != 4 || s.Failures != 3 || depwatchtest.Codes(w, depwatch.OpenRouterFirstPass) != "bad_response 1, http_429 1, provider_error 1" {
		t.Fatalf("first pass = %+v", s)
	}
}

func TestRecordGeminiReadsTheCodeFromTheErrorText(t *testing.T) {
	w := depwatchtest.Install(t)
	recordGemini("generate", time.Now(), nil)
	recordGemini("generate", time.Now(), context.Canceled)
	for _, err := range []error{
		errors.New("googleapi: Error 429: RESOURCE_EXHAUSTED"),
		errors.New("rpc error: code = Unavailable desc = overloaded"),
		context.DeadlineExceeded,
		errors.New("no response from AI"),
	} {
		recordGemini("generate", time.Now(), err)
	}
	s := depwatchtest.Stats(w, depwatch.Gemini)
	if s.Calls != 5 || s.Failures != 4 {
		t.Fatalf("gemini = %+v", s)
	}
}
